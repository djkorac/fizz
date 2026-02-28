//go:build windows

package main

import (
	_ "embed"

	"fizz/platform"
	winplatform "fizz/platform/windows"
)

//go:embed assets/icon.ico
var iconData []byte

// systrayIcon returns the icon data for the system tray.
func systrayIcon() []byte {
	return iconData
}

// windowIcon returns the icon data for popup windows.
func windowIcon() []byte {
	return iconData
}

func newPlatform() platform.Platform {
	return winplatform.NewPlatform()
}
