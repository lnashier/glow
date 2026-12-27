package plug

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
)

// ErrBadLen is returned when the number of bytes to read is not positive.
var ErrBadLen = errors.New("len must be positive")

// StepReadFile reads len bytes from file and calls provided emit function.
// If exact flag is set, it reads exactly len bytes from file.
// io.ErrUnexpectedEOF is returned, without emitting them, if fewer than len bytes are left in the file.
func StepReadFile(ctx context.Context, name string, len int, exact bool, emit func([]byte) error) error {
	if len < 1 {
		return ErrBadLen
	}

	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()

	r := bufio.NewReader(f)

	var rf func(r io.Reader) (int, []byte, error)
	switch {
	case exact:
		rf = func(r io.Reader) (int, []byte, error) {
			buf := make([]byte, len)
			n, err := io.ReadFull(r, buf)
			if err != nil {
				return 0, nil, err
			}
			return n, buf, nil
		}
	default:
		rf = func(r io.Reader) (int, []byte, error) {
			buf := make([]byte, len)
			n, err := r.Read(buf)
			return n, buf[:n], err
		}
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		default:
			n, buf, err := rf(r)
			if n > 0 {
				if emitErr := emit(buf); emitErr != nil {
					return emitErr
				}
			}
			if err != nil {
				if err == io.EOF {
					return nil
				}
				return err
			}
		}
	}
}

// ReadFile read the entire file and calls provided emit function.
func ReadFile(name string, emit func(data any)) error {
	data, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	emit(string(data))
	return nil
}
