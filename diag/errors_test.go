package diag

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"ghala.dev"
)

func TestWriteMappedDBError_HTTPStatusCodes(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"unimplemented", ghala.ErrUnimplemented, http.StatusNotImplemented},
		{"memory_limit", ghala.ErrMemoryLimitExceeded, http.StatusServiceUnavailable},
		{"buffer_pool", ghala.ErrBufferPoolExhausted, http.StatusServiceUnavailable},
		{"locked", ghala.ErrLocked, http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeMappedDBError(rec, tc.err)
			if rec.Code != tc.want {
				t.Fatalf("status(%v) = %d, want %d (body=%s)", tc.err, rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}
