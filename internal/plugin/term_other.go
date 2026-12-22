//go:build !windows

package plugin

func virtualTerminalOutput() func() { return func() {} }
