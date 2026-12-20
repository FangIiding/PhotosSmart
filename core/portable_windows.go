package core

import (
	"errors"
	"golang.org/x/sys/windows"
)

func init() {
	lockData = func(path string) (func(), error) {
		p, e := windows.UTF16PtrFromString(path)
		if e != nil {
			return nil, e
		}
		h, e := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_TEMPORARY|windows.FILE_FLAG_DELETE_ON_CLOSE, 0)
		if e != nil {
			return nil, errors.New("无法锁定 Data 文件夹。请确认程序没有重复运行，且该文件夹可写。")
		}
		return func() { windows.CloseHandle(h) }, nil
	}
	showError = func(msg string) {
		m, _ := windows.UTF16PtrFromString(msg)
		t, _ := windows.UTF16PtrFromString("PhotosSmart")
		windows.MessageBox(0, m, t, windows.MB_ICONERROR)
	}
}
