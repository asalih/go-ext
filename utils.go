package ext

import (
	"io"

	"golang.org/x/xerrors"

	"github.com/asalih/go-ext/common"
	"github.com/asalih/go-ext/disklayout"
	"github.com/asalih/go-ext/syserror"
)

// readFromDisk performs a binary read from disk into the given struct from
// the absolute offset provided.
func readFromDisk(dev io.ReaderAt, abOff int64, v common.Unmarshal) error {
	n := v.SizeBytes()
	buf := make([]byte, n)
	if read, _ := dev.ReadAt(buf, abOff); read < int(n) {
		return syserror.EIO
	}

	return v.UnmarshalBytes(buf)
}

// readSuperBlock reads the SuperBlock from block group 0 in the underlying
// device. There are three versions of the superblock. This function identifies
// and returns the correct version.
func readSuperBlock(dev io.ReaderAt) (disklayout.SuperBlock, error) {
	var sb disklayout.SuperBlock = &disklayout.SuperBlockOld{}
	if err := readFromDisk(dev, disklayout.SbOffset, sb); err != nil {
		return nil, err
	}
	if sb.Revision() == disklayout.OldRev {
		return sb, nil
	}

	sb = &disklayout.SuperBlock32Bit{}
	if err := readFromDisk(dev, disklayout.SbOffset, sb); err != nil {
		return nil, err
	}
	if !sb.IncompatibleFeatures().Is64Bit {
		return sb, nil
	}

	sb = &disklayout.SuperBlock64Bit{}
	if err := readFromDisk(dev, disklayout.SbOffset, sb); err != nil {
		return nil, err
	}
	return sb, nil
}

// blockGroupsCount returns the number of block groups in the ext fs.
func blockGroupsCount(sb disklayout.SuperBlock) uint64 {
	blocksCount := sb.BlocksCount()
	blocksPerGroup := uint64(sb.BlocksPerGroup())

	// Round up the result without an overflow. float64 can compromise precision so do it manually.
	count := blocksCount / blocksPerGroup
	if blocksCount%blocksPerGroup != 0 {
		count++
	}
	return count
}

// blockGroup returns the descriptor of a block group. It is read from the
// descriptor table in block group 0 when it is needed, because the number of
// block groups of a damaged filesystem can be far too high.
func (f *FileSystem) blockGroup(num uint32) (disklayout.BlockGroup, error) {
	if bg, ok := f.bgs.Load(num); ok {
		return bg.(disklayout.BlockGroup), nil
	}
	if uint64(num) >= blockGroupsCount(f.sb) {
		return nil, xerrors.Errorf("invalid block group: %d", num)
	}

	var bg disklayout.BlockGroup = &disklayout.BlockGroup32Bit{}
	if f.sb.IncompatibleFeatures().Is64Bit {
		bg = &disklayout.BlockGroup64Bit{}
	}
	size := uint64(f.sb.BgDescSize())
	if size == 0 {
		size = 64 // Only a damaged 64-bit filesystem has no size.
	}
	off := uint64(f.sb.FirstDataBlock()+1)*f.sb.BlockSize() + uint64(num)*size
	if err := readFromDisk(f.dev, int64(off), bg); err != nil {
		return nil, err
	}
	f.bgs.Store(num, bg)
	return bg, nil
}

// zero fills b with zeros.
func zero(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
