package app

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

type r35Recorder struct{ *httptest.ResponseRecorder }

func (w r35Recorder) FlushError() error { return io.ErrClosedPipe }
func TestR35FlushErrorsSurviveMiddleware(t *testing.T) {
	base := r35Recorder{httptest.NewRecorder()}
	for _, w := range []http.ResponseWriter{&panicGuardResponseWriter{ResponseWriter: base}, &apiVaryResponseWriter{ResponseWriter: base}, &apiGzipResponseWriter{ResponseWriter: base, decided: true}} {
		if err := http.NewResponseController(w).Flush(); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("%T 吞掉下游刷新错误 %v", w, err)
		}
	}
}
