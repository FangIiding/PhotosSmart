package core

import (
	"errors"
	"golang.org/x/sys/windows"
	"unsafe"
)

func init() {
	protectSession = func(data []byte, save bool) ([]byte, error) {
		if len(data) == 0 {
			return nil, errors.New("empty session")
		}
		in := windows.DataBlob{Size: uint32(len(data)), Data: &data[0]}
		var out windows.DataBlob
		var e error
		if save {
			e = windows.CryptProtectData(&in, nil, nil, 0, nil, 1, &out)
		} else {
			e = windows.CryptUnprotectData(&in, nil, nil, 0, nil, 1, &out)
		}
		if e != nil {
			return nil, e
		}
		defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
		return append([]byte(nil), unsafe.Slice(out.Data, out.Size)...), nil
	}
}
