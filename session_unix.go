//go:build unix

package main

import "syscall"

// ownSession keeps signals meant for the engine's process group or terminal away from the browser.
var ownSession = &syscall.SysProcAttr{Setsid: true}
