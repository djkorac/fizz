//go:build linux

package main

import (
	_ "embed"

	"fizz/platform"
	linuxplatform "fizz/platform/linux"
)

//go:embed assets/icon64.png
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
	return linuxplatform.NewPlatform()
}
