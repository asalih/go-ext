package disklayout_test

import (
	"testing"

	"github.com/asalih/go-ext/disklayout"
	"github.com/asalih/go-ext/linux"
)

func TestInodeOldSize(t *testing.T) {
	const sizeLo, hi = 10, 3
	tests := []struct {
		name string
		mode uint16
		want uint64
	}{
		{name: "regular file", mode: linux.ModeRegular | 0o644, want: hi<<32 | sizeLo},
		// The field is the block of the access control list here.
		{name: "directory", mode: linux.ModeDirectory | 0o755, want: sizeLo},
		{name: "symlink", mode: linux.ModeSymlink | 0o777, want: sizeLo},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := disklayout.InodeOld{ModeRaw: tt.mode, SizeLo: sizeLo, SizeHi: hi}
			if got := in.Size(); got != tt.want {
				t.Errorf("Size() = %d, want %d", got, tt.want)
			}
		})
	}
}
