//go:build !linux

package ipcert

import "context"

func discoverContainerRoots(context.Context, string) dockerPublication { return dockerPublication{} }
