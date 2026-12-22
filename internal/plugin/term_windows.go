package plugin

import (
	"os"

	"golang.org/x/sys/windows"
)

// virtualTerminalOutput makes a Windows console interpret the escape
// sequences of the guest. It returns the undo.
func virtualTerminalOutput() func() {
	handle := windows.Handle(os.Stdout.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(handle, &mode); err != nil {
		return func() {}
	}
	if err := windows.SetConsoleMode(handle, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING); err != nil {
		return func() {}
	}
	return func() { _ = windows.SetConsoleMode(handle, mode) }
}
