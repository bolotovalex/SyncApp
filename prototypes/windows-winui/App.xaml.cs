using System.Globalization;
using Microsoft.UI.Windowing;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Controls;
using Microsoft.Windows.Storage.Pickers;

namespace PersonalDrive.WinUIProbe;

public partial class App : Application
{
    private Window window = null!;
    private Button pickButton = null!;
    private TextBlock status = null!;
    private string? folder;
    private bool probing;

    public App() => InitializeComponent();

    protected override void OnLaunched(LaunchActivatedEventArgs args)
    {
        pickButton = new Button { Content = Localize("Choose folder", "Выбрать папку") };
        pickButton.Click += PickFolder;
        status = new TextBlock
        {
            Text = Localize("Select a test folder to start.", "Выберите тестовую папку."),
            TextWrapping = TextWrapping.Wrap
        };
        var panel = new StackPanel { Padding = new Thickness(24), Spacing = 16 };
        panel.Children.Add(pickButton);
        panel.Children.Add(status);

        window = new Window
        {
            Title = Localize("Personal Drive — WinUI probe", "Personal Drive — проверка WinUI"),
            Content = panel
        };
        window.AppWindow.Closing += CheckAfterClose;
        window.Activate();
    }

    private async void PickFolder(object sender, RoutedEventArgs args)
    {
        pickButton.IsEnabled = false;
        try
        {
            var picker = new FolderPicker(window.AppWindow.Id);
            var result = await picker.PickSingleFolderAsync();
            if (result is not null)
            {
                folder = result.Path;
                status.Text = Localize("Close the window to run the background check.",
                    "Закройте окно, чтобы запустить фоновую проверку.") + Environment.NewLine + folder;
            }
        }
        catch (Exception error)
        {
            status.Text = Localize("Folder picker failed.", "Не удалось открыть выбор папки.")
                + $" (0x{error.HResult:X8})";
        }
        finally
        {
            pickButton.IsEnabled = true;
        }
    }

    private async void CheckAfterClose(AppWindow sender, AppWindowClosingEventArgs args)
    {
        if (folder is not { } selectedFolder)
        {
            return;
        }

        args.Cancel = true;
        if (probing)
        {
            return;
        }

        probing = true;
        sender.Hide();
        bool available = await Task.Run(async () =>
        {
            await Task.Delay(TimeSpan.FromSeconds(2));
            return Directory.Exists(selectedFolder);
        });
        folder = null;
        probing = false;
        status.Text = available
            ? Localize("The folder check completed while the window was hidden.",
                "Проверка папки завершилась, пока окно было скрыто.")
            : Localize("The selected folder is no longer available.", "Выбранная папка недоступна.");
        window.Activate();
    }

    private static string Localize(string english, string russian) =>
        CultureInfo.CurrentUICulture.TwoLetterISOLanguageName == "ru" ? russian : english;
}
