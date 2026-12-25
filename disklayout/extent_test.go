package disklayout_test

import (
	"testing"

	"github.com/asalih/go-ext/disklayout"
)

func TestExtentLength(t *testing.T) {
	tests := []struct {
		length    uint16
		blocks    uint32
		unwritten bool
	}{
		{length: 1, blocks: 1},
		{length: 32768, blocks: 32768},
		{length: 32769, blocks: 1, unwritten: true},
		{length: 65535, blocks: 32767, unwritten: true},
	}
	for _, tt := range tests {
		ex := disklayout.Extent{Length: tt.length}
		if got := ex.NumBlocks(); got != tt.blocks {
			t.Errorf("NumBlocks() with length %d = %d, want %d", tt.length, got, tt.blocks)
		}
		if got := ex.IsUnwritten(); got != tt.unwritten {
			t.Errorf("IsUnwritten() with length %d = %v, want %v", tt.length, got, tt.unwritten)
		}
	}
}
