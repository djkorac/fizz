//go:build linux

package clipboard

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

const clipboardTimeout = 5 * time.Second

// clipTool describes a clipboard command and its arguments.
type clipTool struct {
	name string   // binary name for LookPath
	args []string // command-line arguments
}

var readTools = []clipTool{
	{"wl-paste", []string{"--no-newline"}},
	{"xclip", []string{"-selection", "clipboard", "-o"}},
	{"xsel", []string{"--clipboard", "--output"}},
}

var writeTools = []clipTool{
	{"wl-copy", nil},
	{"xclip", []string{"-selection", "clipboard"}},
	{"xsel", []string{"--clipboard", "--input"}},
}

// runReadTool executes a clipboard read tool and returns its output.
// Read tools (xclip -o, wl-paste, xsel --output) exit after outputting data,
// so waiting for completion is correct.
func runReadTool(t clipTool) (string, error) {
	path, err := exec.LookPath(t.name)
	if err != nil {
		return "", fmt.Errorf("%s: not found", t.name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), clipboardTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, t.args...)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s: %w", t.name, err)
	}
	return string(out), nil
}

// runWriteTool starts a clipboard write tool without waiting for it to exit.
// Write tools (xclip, wl-copy, xsel) stay alive to serve the X11/Wayland
// clipboard selection, so waiting would block until another program claims the
// clipboard. The process is reaped in the background to prevent zombies.
func runWriteTool(t clipTool, text string) error {
	path, err := exec.LookPath(t.name)
	if err != nil {
		return fmt.Errorf("%s: not found", t.name)
	}
	cmd := exec.Command(path, t.args...)
	cmd.Stdin = strings.NewReader(text)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%s: %w", t.name, err)
	}
	go cmd.Wait() // reap process when it eventually exits
	return nil
}

// Read returns the current clipboard text content.
func Read() (string, error) {
	var errs []string
	for _, t := range readTools {
		out, err := runReadTool(t)
		if err == nil {
			return out, nil
		}
		errs = append(errs, err.Error())
	}
	return "", fmt.Errorf("all clipboard tools failed: %s", strings.Join(errs, "; "))
}

// Write sets the clipboard text content.
func Write(text string) error {
	var errs []string
	for _, t := range writeTools {
		if err := runWriteTool(t, text); err == nil {
			return nil
		} else {
			errs = append(errs, err.Error())
		}
	}
	return fmt.Errorf("all clipboard tools failed: %s", strings.Join(errs, "; "))
}
