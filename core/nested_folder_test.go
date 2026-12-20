package core

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestNestedFolderDrop(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 16; i++ {
		sub := filepath.Join(root, "相册 "+strconv.Itoa(i), "下一层")
		if err := os.MkdirAll(sub, 0700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"图片.JPG", "忽略.txt"} {
			if err := os.WriteFile(filepath.Join(sub, name), []byte("test"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, recursive := range []bool{false, true} {
		opts := Preferences{Recursive: recursive}.UploadOptions()
		var stats scanStats
		files, err := filterGooglePhotosFilesWithCancel([]string{root}, opts, nil, &stats)
		notice := stats.notice(len(files), len(files))
		if recursive && (notice != nil || stats.unsupported != 16) {
			t.Fatal("unexpected scan summary")
		}
		if !recursive && (notice == nil || stats.skippedDirs != 16 || len(notice.Paths) > 0) {
			t.Fatal("missing anonymous notice")
		}
		if err != nil {
			t.Fatal(err)
		}
		want := 0
		if recursive {
			want = 16
		}
		t.Logf("recursive=%t files=%d", recursive, len(files))
		if len(files) != want {
			t.Fatalf("want %d, got %d", want, len(files))
		}
	}
}
