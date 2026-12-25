package ext_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"testing"
	"testing/iotest"

	ext "github.com/asalih/go-ext"
	"github.com/asalih/go-ext/common"
	"github.com/asalih/go-ext/disklayout"
	"github.com/asalih/go-ext/linux"
	"github.com/asalih/go-ext/syserror"
)

const (
	testInodeSize  = 256
	testInodeCount = 16
	testFileInode  = 12
	testFileName   = "file.bin"

	// unwritten is added to the length of an extent to mark it as unwritten.
	unwritten = 32768
)

// testImage is a minimal ext filesystem with one file in the root directory.
// Every block that holds no file data is filled with non-zero bytes, so a hole
// that is read from disk does not look like zeros.
type testImage struct {
	blkSize int
	data    []byte
}

// newTestImage returns an image with room for the filesystem metadata.
func newTestImage(blkSize int) *testImage {
	img := &testImage{blkSize: blkSize}
	img.alloc(int(img.inodeTable()) + (testInodeCount*testInodeSize+blkSize-1)/blkSize)
	return img
}

// firstDataBlock returns the block of the superblock. The group descriptor, the
// root directory and the inode table follow it in this order.
func (img *testImage) firstDataBlock() uint32 {
	return uint32(1024 / img.blkSize)
}

func (img *testImage) inodeTable() uint32 {
	return img.firstDataBlock() + 3
}

// alloc appends n blocks with stale data and returns the first one.
func (img *testImage) alloc(n int) uint32 {
	first := len(img.data) / img.blkSize
	img.data = append(img.data, bytes.Repeat([]byte{0xee}, n*img.blkSize)...)
	return uint32(first)
}

func (img *testImage) block(blk uint32) []byte {
	return img.data[int(blk)*img.blkSize:][:img.blkSize]
}

// fileBlock returns the content of a written file block. It has no zero bytes.
func (img *testImage) fileBlock(fileBlk int) []byte {
	b := make([]byte, img.blkSize)
	for i := range b {
		b[i] = byte(fileBlk*30+i*7+i/256) | 1
	}
	return b
}

// writeData allocates n blocks for the given file blocks and writes their data.
func (img *testImage) writeData(fileBlk, n int) uint32 {
	first := img.alloc(n)
	for i := 0; i < n; i++ {
		copy(img.block(first+uint32(i)), img.fileBlock(fileBlk+i))
	}
	return first
}

// writePointers allocates a block with the given block pointers. The others are
// zero.
func (img *testImage) writePointers(ptrs map[int]uint32) uint32 {
	blk := img.alloc(1)
	copy(img.block(blk), blockMap(img.blkSize/4, ptrs))
	return blk
}

// writeNode allocates a block with an extent tree node.
func (img *testImage) writeNode(node []byte) uint32 {
	blk := img.alloc(1)
	copy(img.block(blk), node)
	return blk
}

// content returns a file of the given size which is zero except for the given
// file blocks.
func (img *testImage) content(size int, written ...int) []byte {
	b := make([]byte, size)
	for _, blk := range written {
		copy(b[blk*img.blkSize:], img.fileBlock(blk))
	}
	return b
}

// open writes the filesystem metadata and opens the file.
func (img *testImage) open(t *testing.T, size uint64, flags uint32, iBlock []byte) testFile {
	t.Helper()

	f, err := img.fileSystem(t, size, flags, iBlock).Open(testFileName)
	if err != nil {
		t.Fatalf("Open(%s): %v", testFileName, err)
	}
	return f.(testFile)
}

// fileSystem writes the filesystem metadata and opens the filesystem.
func (img *testImage) fileSystem(t *testing.T, size uint64, flags uint32, iBlock []byte) *ext.FileSystem {
	t.Helper()

	le := binary.LittleEndian
	firstDataBlk := img.firstDataBlock()
	dirBlk := firstDataBlk + 2

	sb := img.data[disklayout.SbOffset:][:1024]
	copy(sb, make([]byte, len(sb)))
	le.PutUint32(sb[0:], testInodeCount)
	le.PutUint32(sb[4:], uint32(len(img.data)/img.blkSize))
	le.PutUint32(sb[20:], firstDataBlk)
	for bs := img.blkSize; bs > 1024; bs /= 2 {
		sb[24]++
	}
	le.PutUint32(sb[32:], 1<<30) // One block group.
	le.PutUint32(sb[40:], testInodeCount)
	le.PutUint16(sb[56:], common.EXT_SUPER_MAGIC)
	le.PutUint32(sb[76:], uint32(disklayout.DynamicRev))
	le.PutUint16(sb[88:], testInodeSize)
	le.PutUint32(sb[96:], disklayout.SbDirentFileType|disklayout.SbExtents)

	le.PutUint32(img.block(firstDataBlk + 1)[8:], img.inodeTable())

	dirent := img.block(dirBlk)
	le.PutUint32(dirent[0:], testFileInode)
	le.PutUint16(dirent[4:], uint16(img.blkSize))
	dirent[6] = uint8(len(testFileName))
	dirent[7] = 1 // Regular file.
	copy(dirent[8:], testFileName)

	writeInode := func(num int, mode uint16, size uint64, flags uint32, iBlock []byte) {
		in := img.data[int(img.inodeTable())*img.blkSize+(num-1)*testInodeSize:][:testInodeSize]
		copy(in, make([]byte, len(in)))
		le.PutUint16(in[0:], mode)
		le.PutUint32(in[4:], uint32(size))
		le.PutUint32(in[32:], flags)
		copy(in[40:100], iBlock)
		le.PutUint32(in[108:], uint32(size>>32))
	}
	writeInode(disklayout.RootDirInode, linux.ModeDirectory|0o755, uint64(img.blkSize), 0,
		blockMap(15, map[int]uint32{0: dirBlk}))
	writeInode(testFileInode, linux.ModeRegular|0o644, size, flags, iBlock)

	fsys, err := ext.NewFS(bytes.NewReader(img.data))
	if err != nil {
		t.Fatalf("NewFS: %v", err)
	}
	return fsys
}

type testFile interface {
	io.ReadSeeker
	io.ReaderAt
}

// blockMap encodes n block pointers.
func blockMap(n int, ptrs map[int]uint32) []byte {
	b := make([]byte, n*4)
	for i, ptr := range ptrs {
		binary.LittleEndian.PutUint32(b[i*4:], ptr)
	}
	return b
}

// extent is an entry of a leaf node.
type extent struct {
	fileBlk uint32
	length  uint16
	phyBlk  uint32
}

func leafNode(extents ...extent) []byte {
	b := nodeHeader(len(extents), 0)
	for _, e := range extents {
		b = binary.LittleEndian.AppendUint32(b, e.fileBlk)
		b = binary.LittleEndian.AppendUint16(b, e.length)
		b = binary.LittleEndian.AppendUint16(b, 0)
		b = binary.LittleEndian.AppendUint32(b, e.phyBlk)
	}
	return b
}

// index is an entry of an internal node.
type index struct {
	fileBlk uint32
	child   uint32
}

func indexNode(height int, indexes ...index) []byte {
	b := nodeHeader(len(indexes), height)
	for _, idx := range indexes {
		b = binary.LittleEndian.AppendUint32(b, idx.fileBlk)
		b = binary.LittleEndian.AppendUint32(b, idx.child)
		b = binary.LittleEndian.AppendUint32(b, 0)
	}
	return b
}

func nodeHeader(entries, height int) []byte {
	b := binary.LittleEndian.AppendUint16(nil, disklayout.ExtentMagic)
	b = binary.LittleEndian.AppendUint16(b, uint16(entries))
	b = binary.LittleEndian.AppendUint16(b, uint16(entries))
	b = binary.LittleEndian.AppendUint16(b, uint16(height))
	return binary.LittleEndian.AppendUint32(b, 0)
}

// checkSequential reads the whole file with buffers of several sizes.
func checkSequential(t *testing.T, f testFile, want []byte, wantSum string, bufSizes ...int) {
	t.Helper()

	if sum := fmt.Sprintf("%x", sha256.Sum256(want)); sum != wantSum {
		t.Fatalf("SHA-256 of the expected content = %s, want %s", sum, wantSum)
	}
	for _, bufSize := range bufSizes {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			t.Fatalf("Seek: %v", err)
		}
		h := sha256.New()
		buf := make([]byte, bufSize)
		for off := 0; ; {
			n, err := f.Read(buf)
			if off+n > len(want) || !bytes.Equal(buf[:n], want[off:off+n]) {
				t.Fatalf("Read(%d bytes) at %d returned %d wrong bytes", bufSize, off, n)
			}
			h.Write(buf[:n])
			off += n
			if err == io.EOF && off == len(want) {
				break
			}
			if err != nil || n == 0 {
				t.Fatalf("Read(%d bytes) at %d = %d, %v, file size is %d", bufSize, off-n, n, err, len(want))
			}
		}
		if sum := fmt.Sprintf("%x", h.Sum(nil)); sum != wantSum {
			t.Errorf("SHA-256 with a buffer of %d bytes = %s, want %s", bufSize, sum, wantSum)
		}
	}
}

// checkReadAt reads around the start of each of the given file blocks.
func checkReadAt(t *testing.T, f testFile, want []byte, blkSize int, fileBlks ...int) {
	t.Helper()

	for _, blk := range fileBlks {
		for _, delta := range []int{-blkSize - 1, -1, 0, 1, blkSize / 2} {
			for _, length := range []int{1, 2, blkSize - 1, blkSize, blkSize + 1, 3*blkSize + 5} {
				off := blk*blkSize + delta
				if off < 0 {
					continue
				}
				wantN, wantErr := length, error(nil)
				if off+length > len(want) {
					wantN, wantErr = 0, io.EOF
					if off < len(want) {
						wantN = len(want) - off
					}
				}
				buf := bytes.Repeat([]byte{0xcc}, length)
				n, err := f.ReadAt(buf, int64(off))
				if n != wantN || err != wantErr {
					t.Fatalf("ReadAt(%d bytes, %d) = %d, %v, want %d, %v", length, off, n, err, wantN, wantErr)
				}
				if n > 0 && !bytes.Equal(buf[:n], want[off:off+n]) {
					t.Fatalf("ReadAt(%d bytes, %d) returned wrong bytes", length, off)
				}
			}
		}
	}
}

func TestExtentFileHoles(t *testing.T) {
	tests := []struct {
		name    string
		blkSize int
		blocks  int
		written []int
		sum     string
		root    func(img *testImage) []byte
	}{
		{
			name:    "gaps and unwritten extents",
			sum:     "56ff1a14c9d02ebda098899910e0930032e3111ab51135ccbe6701f05a633ccf",
			blkSize: 1024,
			blocks:  11,
			written: []int{2, 3, 7},
			root: func(img *testImage) []byte {
				return leafNode(
					extent{2, 2, img.writeData(2, 2)},
					extent{5, unwritten + 2, img.alloc(2)},
					extent{7, 1, img.writeData(7, 1)},
				)
			},
		},
		{
			name:    "4K blocks",
			sum:     "c12046d8f7f11ae7385f3759c7571fee307818523250c948ccbe61bad41a7eef",
			blkSize: 4096,
			blocks:  6,
			written: []int{0, 4},
			root: func(img *testImage) []byte {
				return leafNode(
					extent{0, 1, img.writeData(0, 1)},
					extent{1, unwritten + 1, img.alloc(1)},
					extent{4, 1, img.writeData(4, 1)},
				)
			},
		},
		{
			name:    "no extents",
			sum:     "452db5fab03b1995817dd52a1a64bf40b0ac9c9ac4880b715445f72ce4ce45f5",
			blkSize: 1024,
			blocks:  3,
			root:    func(*testImage) []byte { return leafNode() },
		},
		{
			name:    "unwritten extent at the end",
			sum:     "c7ec12348362985a42ae95f3484b64455f52f270f1c3d841811eac85e74dba54",
			blkSize: 1024,
			blocks:  4,
			written: []int{0},
			root: func(img *testImage) []byte {
				return leafNode(
					extent{0, 1, img.writeData(0, 1)},
					extent{1, unwritten + 5, img.alloc(5)},
				)
			},
		},
		{
			// The gaps are before the first entry of a node, inside a leaf,
			// between two leaves and between two internal nodes.
			name:    "extent tree",
			sum:     "d2260f0141a8cad43d03bf30b3cee1004b1393b9149345b723d23217dc4241a8",
			blkSize: 1024,
			blocks:  20,
			written: []int{2, 4, 8, 9, 15},
			root: func(img *testImage) []byte {
				leaf1 := img.writeNode(leafNode(
					extent{2, 1, img.writeData(2, 1)},
					extent{4, 1, img.writeData(4, 1)},
				))
				leaf2 := img.writeNode(leafNode(
					extent{8, 2, img.writeData(8, 2)},
					extent{10, unwritten + 1, img.alloc(1)},
				))
				leaf3 := img.writeNode(leafNode(
					extent{15, 1, img.writeData(15, 1)},
				))
				node1 := img.writeNode(indexNode(1, index{1, leaf1}, index{7, leaf2}))
				node2 := img.writeNode(indexNode(1, index{13, leaf3}))
				return indexNode(2, index{1, node1}, index{12, node2})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			img := newTestImage(tt.blkSize)
			root := tt.root(img)
			size := tt.blocks*tt.blkSize - 300
			want := img.content(size, tt.written...)
			f := img.open(t, uint64(size), disklayout.InExtents, root)

			checkSequential(t, f, want, tt.sum, 7, 1000, tt.blkSize, tt.blkSize+1, 1<<20)
			for blk := 0; blk <= tt.blocks+1; blk++ {
				checkReadAt(t, f, want, tt.blkSize, blk)
			}
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				t.Fatalf("Seek: %v", err)
			}
			if err := iotest.TestReader(f, want); err != nil {
				t.Errorf("TestReader: %.200v", err)
			}
		})
	}
}

func TestBlockMapFileHoles(t *testing.T) {
	const (
		blkSize = 1024
		ptrs    = blkSize / 4

		// First file block of the indirect, the double and the triple indirect
		// block.
		ind    = 12
		double = ind + ptrs
		triple = double + ptrs*ptrs
	)
	tests := []struct {
		name    string
		blocks  int
		written []int
		sum     string
		root    func(img *testImage) map[int]uint32
	}{
		{
			name:    "direct",
			sum:     "7235625bce440e816b24d0378c5ae0c817c854a986ceb5725a3389b87c2bca2b",
			blocks:  9,
			written: []int{1, 4, 5},
			root: func(img *testImage) map[int]uint32 {
				return map[int]uint32{1: img.writeData(1, 1), 4: img.writeData(4, 1), 5: img.writeData(5, 1)}
			},
		},
		{
			name:    "indirect",
			sum:     "75d45221aea948e7bf6d7e43c9cd68fa7c30d58a7c63b3e272ebc70aafc33c4e",
			blocks:  ind + 10,
			written: []int{11, ind + 1, ind + 5},
			root: func(img *testImage) map[int]uint32 {
				return map[int]uint32{
					11: img.writeData(11, 1),
					12: img.writePointers(map[int]uint32{1: img.writeData(ind+1, 1), 5: img.writeData(ind+5, 1)}),
				}
			},
		},
		{
			// The indirect block is missing, as is the first child of the double
			// indirect block.
			name:    "double indirect",
			sum:     "037eddacbb1e682c8d61f744d6e74f22f8055075142e4a4b7921e52a9f0efe45",
			blocks:  double + 3*ptrs,
			written: []int{0, double + ptrs + 3},
			root: func(img *testImage) map[int]uint32 {
				return map[int]uint32{
					0: img.writeData(0, 1),
					13: img.writePointers(map[int]uint32{
						1: img.writePointers(map[int]uint32{3: img.writeData(double+ptrs+3, 1)}),
					}),
				}
			},
		},
		{
			// The double indirect block is missing. The triple indirect block has
			// a hole at each of its levels.
			name:    "triple indirect",
			sum:     "1d414cd816ad5bb819c3589cd853fc2e0ee4ce2853e1e5559f0052169253d970",
			blocks:  triple + ptrs*ptrs + 3*ptrs,
			written: []int{double - 1, triple + ptrs*ptrs + ptrs + 2},
			root: func(img *testImage) map[int]uint32 {
				return map[int]uint32{
					12: img.writePointers(map[int]uint32{ptrs - 1: img.writeData(double-1, 1)}),
					14: img.writePointers(map[int]uint32{
						1: img.writePointers(map[int]uint32{
							1: img.writePointers(map[int]uint32{
								2: img.writeData(triple+ptrs*ptrs+ptrs+2, 1),
							}),
						}),
					}),
				}
			},
		},
		{
			name:   "no blocks",
			sum:    "aa282b0be0ad00571e5899ac2756c437949c8ab3c426b94e1181a7cafae38d18",
			blocks: triple + 5,
			root:   func(*testImage) map[int]uint32 { return nil },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			img := newTestImage(blkSize)
			root := blockMap(15, tt.root(img))
			size := tt.blocks*blkSize - 300
			want := img.content(size, tt.written...)
			f := img.open(t, uint64(size), 0, root)

			checkSequential(t, f, want, tt.sum, 1000, blkSize, 1<<20)
			checkReadAt(t, f, want, blkSize, 0, 1, ind, double, double+ptrs, triple, tt.blocks-1, tt.blocks, tt.blocks+1)
			for _, blk := range tt.written {
				checkReadAt(t, f, want, blkSize, blk, blk+1)
			}
			if size < 1<<20 {
				if _, err := f.Seek(0, io.SeekStart); err != nil {
					t.Fatalf("Seek: %v", err)
				}
				if err := iotest.TestReader(f, want); err != nil {
					t.Errorf("TestReader: %.200v", err)
				}
			}
		})
	}
}

// A block map can not address every offset that fits into the inode size.
func TestBlockMapFileBeyondLastBlock(t *testing.T) {
	const maxSize = (12 + 256 + 256*256 + 256*256*256) * 1024

	img := newTestImage(1024)
	f := img.open(t, 1<<40, 0, blockMap(15, map[int]uint32{14: img.writePointers(nil)}))

	n, err := f.ReadAt(make([]byte, 100), maxSize-10)
	if n != 10 || !errors.Is(err, syserror.EIO) {
		t.Errorf("ReadAt at the last block = %d, %v, want 10, %v", n, err, syserror.EIO)
	}
}

// A damaged extent tree node must not be taken for a hole.
func TestExtentFileDamagedNode(t *testing.T) {
	img := newTestImage(1024)
	leaf := img.writeNode(leafNode(extent{0, 1, img.writeData(0, 1)}))
	damaged := img.writeNode(make([]byte, 1024))
	f := img.open(t, 2048, disklayout.InExtents, indexNode(1, index{0, leaf}, index{1, damaged}))

	got, err := io.ReadAll(f)
	if !errors.Is(err, syserror.EIO) {
		t.Errorf("ReadAll error = %v, want %v", err, syserror.EIO)
	}
	if !bytes.Equal(got, img.fileBlock(0)) {
		t.Errorf("ReadAll returned %d bytes, want the first block", len(got))
	}
}

// Read must advance by the bytes it returned, also when it returns an error.
func TestReadAfterPartialRead(t *testing.T) {
	img := newTestImage(1024)
	last := img.writeData(1, 1)
	f := img.open(t, 3072, disklayout.InExtents, leafNode(extent{1, 2, last})) // Ends after the image.

	buf := make([]byte, 4096)
	n, err := f.Read(buf)
	if n != 2048 || !errors.Is(err, syserror.EIO) {
		t.Fatalf("Read = %d, %v, want 2048, %v", n, err, syserror.EIO)
	}
	if !bytes.Equal(buf[:n], img.content(2048, 1)) {
		t.Error("Read returned wrong bytes")
	}
	if n, err := f.Read(buf); n != 0 || !errors.Is(err, syserror.EIO) {
		t.Errorf("second Read = %d, %v, want 0, %v", n, err, syserror.EIO)
	}
}

func TestReadPastEnd(t *testing.T) {
	img := newTestImage(1024)
	f := img.open(t, 1500, disklayout.InExtents, leafNode(extent{0, 2, img.writeData(0, 2)}))

	// ReadAt does not depend on the position of Read.
	for _, pos := range []int64{0, 1000, 5000} {
		if _, err := f.Seek(pos, io.SeekStart); err != nil {
			t.Fatalf("Seek: %v", err)
		}
		checkReadAt(t, f, img.content(2048, 0, 1)[:1500], 1024, 0, 1, 2, 3)
	}
	if n, err := f.Read(make([]byte, 10)); n != 0 || err != io.EOF {
		t.Errorf("Read past the end = %d, %v, want 0, EOF", n, err)
	}
}

// A damaged extent tree must end, and it must not hide the folder of the file.
func TestExtentTreeLoop(t *testing.T) {
	const fanOut = 80
	tests := map[string]struct {
		root func(img *testImage) []byte
		read []byte // What can be read before the damaged node.
	}{
		"node is its own child": {
			root: func(img *testImage) []byte {
				blk := img.alloc(1)
				copy(img.block(blk), indexNode(1, index{child: blk}))
				return indexNode(2, index{child: blk})
			},
		},
		"node is a child twice": {
			root: func(img *testImage) []byte {
				blk := img.writeNode(leafNode(extent{0, 1, img.writeData(0, 1)}))
				return indexNode(1, index{0, blk}, index{1, blk})
			},
			read: newTestImage(1024).fileBlock(0),
		},
		"node is a child many times": {
			root: func(img *testImage) []byte {
				blk := img.writeNode(leafNode())
				for height := 1; height < 5; height++ {
					var indexes []index
					for i := uint32(0); i < fanOut; i++ {
						indexes = append(indexes, index{fileBlk: i, child: blk})
					}
					blk = img.writeNode(indexNode(height, indexes...))
				}
				return indexNode(5, index{child: blk})
			},
			read: make([]byte, 1024), // The first path leads to an empty leaf.
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			img := newTestImage(1024)
			iBlock := tt.root(img)
			fsys := img.fileSystem(t, 2048, disklayout.InExtents, iBlock)

			entries, err := fsys.ReadDir("/")
			if err != nil || len(entries) != 1 || entries[0].Name() != testFileName {
				t.Fatalf("ReadDir = %v, %v, want the damaged file", entries, err)
			}
			f, err := fsys.Open(testFileName)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			got, err := io.ReadAll(f)
			if !errors.Is(err, syserror.EIO) || !bytes.Equal(got, tt.read) {
				t.Errorf("ReadAll = %d bytes, %v, want %d bytes, %v", len(got), err, len(tt.read), syserror.EIO)
			}
		})
	}
}
