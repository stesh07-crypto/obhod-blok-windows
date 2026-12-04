//go:build !windows

package backend

import "fmt"

// runVKLoginWindow is only implemented on Windows. The stub keeps binding
// generation and non-Windows builds working.
func runVKLoginWindow(cookiesPath string) (string, error) {
	return "", fmt.Errorf("вход в VK поддерживается только в Windows")
}
