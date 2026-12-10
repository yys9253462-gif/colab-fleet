package main

import (
	"net"
	"os"
	"strconv"
	"testing"
)

func TestDesktopListenerKeepsBrowserOriginAndAvoidsOccupiedPort(t *testing.T) {
	t.Chdir(t.TempDir())
	occupied, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	preferred := occupied.Addr().(*net.TCPAddr).Port
	listener, err := desktopListener(preferred, false)
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().(*net.TCPAddr)
	if !addr.IP.IsLoopback() || preferred == addr.Port {
		listener.Close()
		t.Fatalf("没有分配独立的本机端口：%s", addr)
	}
	listener.Close()
	if err := os.WriteFile("desktop.port", []byte(strconv.Itoa(addr.Port)), 0600); err != nil {
		t.Fatal(err)
	}
	restarted, err := desktopListener(preferred, true)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	if restarted.Addr().String() != addr.String() {
		t.Fatalf("重启后浏览器来源有变：%s → %s", addr, restarted.Addr())
	}
}
