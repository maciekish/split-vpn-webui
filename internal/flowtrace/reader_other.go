//go:build !linux

package flowtrace

import "errors"

type Reader struct{}

var errUnsupported = errors.New("NFLOG requires Linux")

func Open() (*Reader, error)              { return nil, errUnsupported }
func (*Reader) Receive() ([]Event, error) { return nil, errUnsupported }
func (*Reader) Close() error              { return nil }
