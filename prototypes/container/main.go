package main

import (
	"fmt"
	"runtime"
)

func main() {
	fmt.Printf("Personal Drive M0 container probe: %s/%s\n", runtime.GOOS, runtime.GOARCH)
}
