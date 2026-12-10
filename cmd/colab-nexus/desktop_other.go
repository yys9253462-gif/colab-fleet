//go:build !windows

package main

const desktopCLIUsage = ""

func handleDesktopLaunch([]string) (bool, error) { return false, nil }
