package plug_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lnashier/glow/flow/plug"
)

func TestStepReadFile(t *testing.T) {
	errEmit := errors.New("emit failed")
	tests := []struct {
		name    string
		content string
		len     int
		exact   bool
		emitErr error
		want    []string
		wantErr error
	}{
		{name: "partial last read", content: "hello", len: 4, want: []string{"hell", "o"}},
		{name: "empty file", content: "", len: 4},
		{name: "exact", content: "hellohey", len: 4, exact: true, want: []string{"hell", "ohey"}},
		{name: "exact empty file", content: "", len: 4, exact: true},
		{name: "exact short read", content: "hello", len: 4, exact: true, want: []string{"hell"}, wantErr: io.ErrUnexpectedEOF},
		{name: "emit error", content: "hello", len: 4, emitErr: errEmit, want: []string{"hell"}, wantErr: errEmit},
		{name: "bad len", content: "hello", len: 0, wantErr: plug.ErrBadLen},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name := filepath.Join(t.TempDir(), "in.txt")
			if err := os.WriteFile(name, []byte(tt.content), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			var got []string
			err := plug.StepReadFile(ctx, name, tt.len, tt.exact, func(b []byte) error {
				got = append(got, string(b))
				return tt.emitErr
			})
			if ctx.Err() != nil {
				t.Fatal("did not return at the end of file")
			}
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("err = %v, want %v", err, tt.wantErr)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}
