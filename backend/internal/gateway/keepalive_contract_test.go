package gateway

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

type sseWriteRecorder struct {
	*httptest.ResponseRecorder
	writes   []string
	flushes  int
	failAt   int
	writeErr error
}

func (w *sseWriteRecorder) Write(p []byte) (int, error) {
	w.writes = append(w.writes, string(p))
	if len(w.writes) == w.failAt {
		if w.writeErr != nil {
			return 0, w.writeErr
		}
		return len(p) - 1, nil
	}
	return w.ResponseRecorder.Write(p)
}
func (w *sseWriteRecorder) Flush() { w.flushes++; w.ResponseRecorder.Flush() }

func TestSharedSSEWriterPreservesWriteAndFlushContract(t *testing.T) {
	for _, tc := range []struct {
		name  string
		send  func(http.ResponseWriter) error
		parts []string
	}{
		{"image_ping", writeSSEPing, []string{"event: ping\ndata: {}\n\n"}},
		{"done", writeSSEDone, []string{"data: [DONE]\n\n"}},
		{"data", func(w http.ResponseWriter) error { return writeSSEData(w, []byte("{}")) }, []string{"data: ", "{}", "\n\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &sseWriteRecorder{ResponseRecorder: httptest.NewRecorder()}
			if err := tc.send(w); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(w.writes, tc.parts) || w.flushes != 1 {
				t.Fatalf("write boundaries or flush changed: %q flush=%d", w.writes, w.flushes)
			}
			for failAt := 1; failAt <= len(tc.parts); failAt++ {
				for _, cause := range []error{nil, errors.New("disconnected")} {
					w := &sseWriteRecorder{ResponseRecorder: httptest.NewRecorder(), failAt: failAt, writeErr: cause}
					want := cause
					if want == nil {
						want = io.ErrShortWrite
					}
					if err := tc.send(w); !errors.Is(err, want) || w.flushes != 0 || !reflect.DeepEqual(w.writes, tc.parts[:failAt]) {
						t.Fatalf("failure contract changed: %v writes=%q flush=%d", err, w.writes, w.flushes)
					}
				}
			}
		})
	}
}
