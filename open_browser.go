package main

import (
	"fmt"
	"os/exec"
	"runtime"
)

func openBrowserCommand(goos, rawURL string) (string, []string, error) {
	switch goos {
	case "darwin":
		return "open", []string{rawURL}, nil
	case "windows":
		return "rundll32", []string{"url.dll,FileProtocolHandler", rawURL}, nil
	case "linux", "freebsd", "openbsd", "netbsd":
		return "xdg-open", []string{rawURL}, nil
	default:
		return "", nil, fmt.Errorf("unsupported platform %s", goos)
	}
}

func openBrowser(rawURL string) error {
	name, args, err := openBrowserCommand(runtime.GOOS, rawURL)
	if err != nil {
		return err
	}
	cmd := exec.Command(name, args...)
	if runtime.GOOS == "darwin" {
		return cmd.Run()
	}
	return cmd.Start()
}
