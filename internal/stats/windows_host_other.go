//go:build !linux

package stats

func newWindowsHostSource() windowsHostSource { return nil }

func windowsScriptStarter(string) func() (windowsHostProcess, error) { return nil }
