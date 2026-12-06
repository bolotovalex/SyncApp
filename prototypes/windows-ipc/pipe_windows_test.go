package ipc

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

func TestAnonymousClientDenied(t *testing.T) {
	name := `\\.\pipe\PersonalDrive.M0.` + rand.Text()
	listener, err := listen(name)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		t.Fatal(err)
	}
	impersonate := windows.NewLazySystemDLL("advapi32.dll").NewProc("ImpersonateAnonymousToken")
	runtime.LockOSThread()
	// Keep the goroutine pinned until the thread has reverted to its normal identity.
	ok, _, err := impersonate.Call(uintptr(windows.CurrentThread()))
	if ok == 0 {
		runtime.UnlockOSThread()
		t.Fatalf("impersonate anonymous token: %v", err)
	}

	handle, openErr := windows.CreateFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE, 0,
		nil, windows.OPEN_EXISTING, 0, 0)
	if revertErr := windows.RevertToSelf(); revertErr != nil {
		if openErr == nil {
			windows.CloseHandle(handle)
		}
		// Exiting while locked makes the runtime discard the impersonating thread.
		t.Fatalf("revert anonymous impersonation: %v", revertErr)
	}
	runtime.UnlockOSThread()

	if openErr == nil {
		windows.CloseHandle(handle)
		t.Fatal("anonymous client opened the per-user pipe")
	}
	if !errors.Is(openErr, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("open pipe as anonymous client: got %v, want access denied", openErr)
	}
}

func TestSameUserRoundTrip(t *testing.T) {
	name := `\\.\pipe\PersonalDrive.M0.` + rand.Text()
	listener, err := listen(name)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	done := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			err = exchange(conn)
		}
		done <- err
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := winio.DialPipeContext(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, "PING"); err != nil {
		t.Fatal(err)
	}
	var response [4]byte
	if _, err := io.ReadFull(conn, response[:]); err != nil {
		t.Fatal(err)
	}
	if string(response[:]) != "PONG" {
		t.Fatalf("unexpected response %q", response)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestDotNetRoundTrip(t *testing.T) {
	probe := os.Getenv("PERSONAL_DRIVE_DOTNET_PROBE")
	if probe == "" {
		t.Skip("set PERSONAL_DRIVE_DOTNET_PROBE to the published Probe.dll")
	}
	const prefix = `\\.\pipe\`
	name := "PersonalDrive.M0." + rand.Text()
	listener, err := listen(prefix + name)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	done := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			err = exchange(conn)
		}
		done <- err
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "dotnet", probe, name).CombinedOutput()
	if err != nil {
		t.Fatalf("run .NET probe: %v\n%s", err, output)
	}
	if strings.TrimSpace(string(output)) != "PONG" {
		t.Fatalf("unexpected probe output %q", output)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
