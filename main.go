//go:build !cli

package main

import (
	"embed"
	"fmt"
	"os"
	"path/filepath"

	"app/core"
	"app/internal/cli"
	"app/internal/gui"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

//go:embed all:frontend/dist
var assets embed.FS

//go:embed rules.json
var defaultRules []byte

var title = "gotohp v" + getAppVersion()

func main() {
	exe, err := os.Executable()
	if err != nil {
		core.StartupError(err)
		return
	}
	unlock, err := core.InitPortable(filepath.Join(filepath.Dir(exe), "Data"), defaultRules)
	if err != nil {
		core.StartupError(err)
		return
	}
	defer unlock()

	// Run the CLI when the arguments name one of its commands; otherwise start the GUI.
	if cli.IsCLIInvocation(os.Args[1:]) {
		status := cli.Run(os.Args[1:], cli.Info{
			ExecutableName: "gotohp",
			HasGUI:         true,
			Version:        getAppVersion(),
		})
		unlock()
		os.Exit(status)
	}

	runGUI()
}

func runGUI() {
	cache, cleanup, err := core.NewCache()
	if err != nil {
		core.StartupError(err)
		return
	}
	defer cleanup()
	os.Setenv("WEBVIEW2_USER_DATA_FOLDER", cache)
	if err := core.StartPerformance(); err != nil {
		core.StartupError(err)
		return
	}
	title = "Google 相册 · 智能直传 v" + getAppVersion()
	os.Unsetenv("FRONTEND_DEVSERVER_URL")

	configManager := &core.ConfigManager{}
	wailsApp := application.New(application.Options{
		Name:        "PhotosSmart",
		Windows:     application.WindowsOptions{WebviewUserDataPath: cache},
		Description: "Google Photos unofficial client",
		Services: []application.Service{
			application.NewService(configManager),
		},
		Assets: application.AssetOptions{
			Handler: application.BundledAssetFileServer(assets),
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
	})

	window := wailsApp.Window.NewWithOptions(application.WebviewWindowOptions{
		Title:               title,
		Frameless:           false,
		Width:               500,
		Height:              740,
		EnableFileDrop:      true,
		DisableResize:       false,
		MaximiseButtonState: application.ButtonDisabled,
		BackgroundType:      application.BackgroundTypeTranslucent,
		Mac: application.MacWindow{
			InvisibleTitleBarHeight: 0,
			Backdrop:                application.MacBackdropTranslucent,
			TitleBar:                application.MacTitleBarHiddenInset,
		},
		URL: "/",
	})

	uploadManager := core.NewUploadManager(gui.NewWailsReporter(wailsApp), wailsApp.Logger)

	wailsApp.Event.On("resumeLast", func(e *application.CustomEvent) {
		if account, ok := e.Data.(string); ok {
			go uploadManager.ResumeLast(account)
		}
	})
	// Listen for upload cancel event
	wailsApp.Event.On("uploadCancel", func(e *application.CustomEvent) {
		uploadManager.Cancel()
	})

	window.OnWindowEvent(events.Common.WindowFilesDropped, func(event *application.WindowEvent) {
		paths := event.Context().DroppedFiles()
		dropTarget := event.Context().DropTargetDetails()

		var dropZone string
		if dropTarget != nil {
			dropZone = dropTarget.Attributes["data-drop-zone"]
			wailsApp.Logger.Info("Drop target detected",
				"dropZone", dropZone,
				"elementID", dropTarget.ElementID)
		}

		// Emit event to frontend with drop details
		wailsApp.Event.Emit("files-dropped", core.FilesDroppedEvent{
			Files:    paths,
			DropZone: dropZone,
		})
	})

	// Listen for upload request from frontend (after drop zone is determined)
	wailsApp.Event.On("startUpload", func(e *application.CustomEvent) {
		if data, ok := e.Data.(core.StartUploadEvent); ok {
			wailsApp.Logger.Info("Starting upload", "fileCount", len(data.Files))
			uploadManager.Upload(data.Files, configManager.SessionUploadOptions())
		} else {
			wailsApp.Logger.Error("startUpload: unexpected data type", "type", fmt.Sprintf("%T", e.Data))
		}
	})

	err = wailsApp.Run()
	if err != nil {
		core.StartupError(err)
		return
	}
}
