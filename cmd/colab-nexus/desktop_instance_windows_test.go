package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
)

func TestDesktopInstanceRetriesInitialProbe(t *testing.T) {
	var probes atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if probes.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		io.WriteString(w, `{"status":"ok","role":"all","mode":"live","version":"v2.2.24","instance_id":"9099746f-fb11-4210-8596-3c3f77af5df7"}`)
	}))
	defer s.Close()
	f, err := os.CreateTemp(t.TempDir(), "desktop.lock")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err = saveDesktopInstance(t.Context(), f, s.URL+"/"); err != nil {
		t.Fatalf("初始探针波动后未重试 %v", err)
	}
	info, err := f.Stat()
	if err != nil || info.Size() != 37 || probes.Load() != 2 {
		t.Fatal("实例标记不完整或请求次数异常")
	}
}
