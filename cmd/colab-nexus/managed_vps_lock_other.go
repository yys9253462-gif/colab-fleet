//go:build !linux

package main

func managedVPSValidationLocked(string) (bool, error) { return false, nil }
