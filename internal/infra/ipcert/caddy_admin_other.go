//go:build !linux

package ipcert

import (
	"context"
	"net"
)

func containerAdminDialer(int) (func(context.Context, string, string) (net.Conn, error), bool, bool) {
	return nil, false, false
}
