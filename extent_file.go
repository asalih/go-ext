package ext

import (
	"io"
	"math"
	"sort"

	"github.com/asalih/go-ext/disklayout"
	"github.com/asalih/go-ext/syserror"
)

// extentFile is a type of regular file which uses extents to store file data.
//
// +stateify savable
type extentFile struct {
	regFile regularFile

	// root is the root extent node. This lives in the 60 byte diskInode.Data().
	// Immutable.
	root disklayout.ExtentNode
}

// Compiles only if extentFile implements io.ReaderAt.
var _ io.ReaderAt = (*extentFile)(nil)

// newExtentFile is the extent file constructor. It reads the entire extent
// tree into memory.
// TODO(b/134676337): Build extent tree on demand to reduce memory usage.
func newExtentFile(args inodeArgs) (*extentFile, error) {
	file := &extentFile{}
	file.regFile.impl = file
	file.regFile.inode.init(args, &file.regFile)
	err := file.buildExtTree()
	if err != nil {
		return nil, err
	}
	return file, nil
}

// buildExtTree builds the extent tree by reading it from disk by doing
// running a simple DFS. It first reads the root node from the inode struct in
// memory. Then it recursively builds the rest of the tree by reading it off
// disk.
//
// Precondition: inode flag InExtents must be set.
func (f *extentFile) buildExtTree() error {
	rootNodeData := f.regFile.inode.diskInode.Data()

	f.root.Header.UnmarshalBytes(rootNodeData[:disklayout.ExtentHeaderSize])

	// Root node can not have more than 4 entries: 60 bytes = 1 header + 4 entries.
	if f.root.Header.NumEntries > 4 {
		// read(2) specifies that EINVAL should be returned if the file is unsuitable
		// for reading.
		return syserror.EINVAL
	}

	f.root.Entries = make([]disklayout.ExtentEntryPair, f.root.Header.NumEntries)
	for i, off := uint16(0), disklayout.ExtentEntrySize; i < f.root.Header.NumEntries; i, off = i+1, off+disklayout.ExtentEntrySize {
		var curEntry disklayout.ExtentEntry
		if f.root.Header.Height == 0 {
			// Leaf node.
			curEntry = &disklayout.Extent{}
		} else {
			// Internal node.
			curEntry = &disklayout.ExtentIdx{}
		}
		curEntry.UnmarshalBytes(rootNodeData[off : off+disklayout.ExtentEntrySize])
		f.root.Entries[i].Entry = curEntry
	}

	// If this node is internal, perform DFS.
	if f.root.Header.Height > 0 {
		visited := make(map[uint64]struct{})
		for i := uint16(0); i < f.root.Header.NumEntries; i++ {
			var err error
			if f.root.Entries[i].Node, err = f.buildExtTreeFromDisk(f.root.Entries[i].Entry, f.root.Header.Height-1, visited); err != nil {
				return err
			}
		}
	}

	return nil
}

// buildExtTreeFromDisk reads the extent tree nodes from disk and recursively
// builds the tree. Performs a simple DFS. It returns the ExtentNode pointed to
// by the ExtentEntry.
//
// The node must have the given height, and its block must not be in visited. A
// damaged tree could otherwise lead back to one of its own nodes without an end.
// Such a node is replaced by one without a magic number, so that only reading the
// file data under it fails, and not the listing of the folder.
func (f *extentFile) buildExtTreeFromDisk(entry disklayout.ExtentEntry, height uint16, visited map[uint64]struct{}) (*disklayout.ExtentNode, error) {
	blk := entry.PhysicalBlock()
	if _, ok := visited[blk]; ok {
		return &disklayout.ExtentNode{}, nil
	}
	visited[blk] = struct{}{}

	var header disklayout.ExtentHeader
	off := blk * f.regFile.inode.blkSize
	err := readFromDisk(f.regFile.inode.fsR.dev, int64(off), &header)
	if err != nil {
		return nil, err
	}
	if header.Height != height {
		return &disklayout.ExtentNode{}, nil
	}

	entries := make([]disklayout.ExtentEntryPair, header.NumEntries)
	for i, off := uint16(0), off+disklayout.ExtentEntrySize; i < header.NumEntries; i, off = i+1, off+disklayout.ExtentEntrySize {
		var curEntry disklayout.ExtentEntry
		if header.Height == 0 {
			// Leaf node.
			curEntry = &disklayout.Extent{}
		} else {
			// Internal node.
			curEntry = &disklayout.ExtentIdx{}
		}

		err := readFromDisk(f.regFile.inode.fsR.dev, int64(off), curEntry)
		if err != nil {
			return nil, err
		}
		entries[i].Entry = curEntry
	}

	// If this node is internal, perform DFS.
	if header.Height > 0 {
		for i := uint16(0); i < header.NumEntries; i++ {
			var err error
			entries[i].Node, err = f.buildExtTreeFromDisk(entries[i].Entry, header.Height-1, visited)
			if err != nil {
				return nil, err
			}
		}
	}

	return &disklayout.ExtentNode{Header: header, Entries: entries}, nil
}

// ReadAt implements io.ReaderAt.ReadAt.
func (f *extentFile) ReadAt(dst []byte, off int64) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}

	if off < 0 {
		return 0, syserror.EINVAL
	}

	offset := uint64(off)
	size := f.regFile.inode.diskInode.Size()
	if offset >= size {
		return 0, io.EOF
	}

	toRead := len(dst)
	if uint64(toRead) > size-offset {
		toRead = int(size - offset)
	}

	read := 0
	for read < toRead {
		n, err := f.read(offset+uint64(read), dst[read:toRead])
		read += n
		if err != nil {
			return read, err
		}
	}
	if read < len(dst) {
		return read, io.EOF
	}
	return read, nil
}

// read reads file data from the extent or the hole at the given file offset. It
// stops at the end of it, so the caller has to continue with the next one.
func (f *extentFile) read(off uint64, dst []byte) (int, error) {
	blkSize := f.regFile.inode.blkSize
	fileBlk := off / blkSize
	ex, endBlk, err := f.findExtent(fileBlk)
	if err != nil {
		return 0, err
	}

	// Compare blocks, the end of the last hole does not fit in a byte offset.
	toRead := len(dst)
	if (off+uint64(toRead)-1)/blkSize >= endBlk {
		toRead = int(endBlk*blkSize - off)
	}

	if ex == nil || ex.IsUnwritten() {
		zero(dst[:toRead])
		return toRead, nil
	}

	phyBlk := ex.PhysicalBlock() + fileBlk - uint64(ex.FileBlock())
	n, _ := f.regFile.inode.fsR.dev.ReadAt(dst[:toRead], int64(phyBlk*blkSize+off%blkSize))
	if n < toRead {
		return n, syserror.EIO
	}
	return n, nil
}

// findExtent returns the extent which covers the given file block, and the
// first file block after the extent. If the file block is in a hole, the extent
// is nil and the returned file block is the first one after the hole.
func (f *extentFile) findExtent(fileBlk uint64) (*disklayout.Extent, uint64, error) {
	endBlk := uint64(math.MaxUint64)
	node := &f.root
	for {
		// The entries of a damaged node are unknown, so do not report a hole.
		if node.Header.Magic != disklayout.ExtentMagic {
			return nil, 0, syserror.EIO
		}

		// Perform a binary search for the last entry which starts at or before the
		// file block. A highly fragmented filesystem can have upto 340 entries and
		// so linear search should be avoided.
		next := sort.Search(len(node.Entries), func(i int) bool {
			return uint64(node.Entries[i].Entry.FileBlock()) > fileBlk
		})
		if next < len(node.Entries) {
			endBlk = uint64(node.Entries[next].Entry.FileBlock())
		}
		if next == 0 {
			return nil, endBlk, nil
		}

		found := node.Entries[next-1]
		if node.Header.Height > 0 {
			node = found.Node
			continue
		}

		ex := found.Entry.(*disklayout.Extent)
		if exEnd := uint64(ex.FileBlock()) + uint64(ex.NumBlocks()); fileBlk < exEnd {
			return ex, exEnd, nil
		}
		return nil, endBlk, nil
	}
}
