package ext_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io/fs"
	"testing"

	ext "github.com/asalih/go-ext"
	"github.com/asalih/go-ext/disklayout"
	"github.com/asalih/go-ext/linux"
	"github.com/asalih/go-ext/syserror"
)

// A damaged filesystem must return an error, not stop the program.
func TestDamagedFileSystem(t *testing.T) {
	le := binary.LittleEndian
	for _, tt := range []struct {
		name   string
		damage func(img *testImage)
		// rootOK is true if the root inode can be read.
		rootOK bool
	}{
		{name: "entry with an inode of no block group", damage: func(img *testImage) {
			le.PutUint32(img.block(img.firstDataBlock()+2), 1<<31)
		}, rootOK: true},
		{name: "no inodes per group", damage: func(img *testImage) {
			le.PutUint32(img.data[disklayout.SbOffset+40:], 0)
		}},
		{name: "no blocks per group", damage: func(img *testImage) {
			le.PutUint32(img.data[disklayout.SbOffset+32:], 0)
		}},
		{name: "root inode cannot be read", damage: func(img *testImage) {
			le.PutUint32(img.block(img.firstDataBlock() + 1)[8:], 1<<30)
		}},
		{name: "block size of 0", damage: func(img *testImage) {
			le.PutUint32(img.data[disklayout.SbOffset+24:], 54)
		}},
		{name: "block size below 1024", damage: func(img *testImage) {
			le.PutUint32(img.data[disklayout.SbOffset+24:], 1<<32-1)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			img := newTestImage(1024)
			img.fileSystem(t, 0, 0, nil)
			tt.damage(img)

			fsys, err := ext.NewFS(bytes.NewReader(img.data))
			if err != nil {
				return
			}
			if _, err := fsys.ReadDir("/"); err == nil {
				t.Error("ReadDir(/) returned no error")
			}
			if _, err := fsys.Open(testFileName); err == nil {
				t.Errorf("Open(%s) returned no error", testFileName)
			}
			_, err = fsys.Stat("/")
			if tt.rootOK != (err == nil) {
				t.Errorf("Stat(/) = %v", err)
			}
		})
	}
}

// countingReader counts the bytes that are read.
type countingReader struct {
	*bytes.Reader
	n int
}

func (r *countingReader) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.Reader.ReadAt(p, off)
	r.n += n
	return n, err
}

// damagedSymlink turns the test file into a symlink with a damaged size.
func damagedSymlink(size uint64) func(img *testImage) {
	return func(img *testImage) {
		in := img.data[int(img.inodeTable())*img.blkSize+(testFileInode-1)*testInodeSize:]
		binary.LittleEndian.PutUint16(in, linux.ModeSymlink|0o777)
		binary.LittleEndian.PutUint32(in[4:], uint32(size))
		binary.LittleEndian.PutUint32(in[108:], uint32(size>>32))
	}
}

// Only the symlink itself cannot be read. The files next to it stay readable.
func TestDamagedSymlink(t *testing.T) {
	for _, tt := range []struct {
		name string
		size uint64
	}{
		{name: "4 GB", size: 1<<32 - 1},
		{name: "negative size", size: 1 << 63},
		{name: "above the block size", size: 1025},
		{name: "target with a damaged block", size: 90},
	} {
		t.Run(tt.name, func(t *testing.T) {
			img := newTestImage(1024)
			img.fileSystem(t, 0, 0, blockMap(15, map[int]uint32{0: 1 << 30}))
			damagedSymlink(tt.size)(img)

			fsys, err := ext.NewFS(bytes.NewReader(img.data))
			if err != nil {
				t.Fatalf("NewFS: %v", err)
			}
			entries, err := fsys.ReadDir("/")
			if err != nil || len(entries) != 1 {
				t.Fatalf("ReadDir(/) = %v, %v", entries, err)
			}
			file, err := fsys.Open(testFileName)
			if err != nil {
				t.Fatalf("Open(%s): %v", testFileName, err)
			}
			if n, err := file.Read(make([]byte, 10)); n != 0 || !errors.Is(err, syserror.EIO) {
				t.Errorf("Read = %d, %v, want 0, %v", n, err, syserror.EIO)
			}
		})
	}
}

// Damaged counts must not read the whole image as block groups, and the files
// must stay readable.
func TestDamagedCounts(t *testing.T) {
	const huge = 1<<32 - 1
	for _, tt := range []struct {
		name                       string
		blocks, blocksHigh, inodes uint32
		descriptorSize             uint16
	}{
		{name: "blocks", blocks: huge, blocksHigh: huge, inodes: testInodeCount, descriptorSize: 64},
		{name: "blocks and inodes", blocks: huge, blocksHigh: huge, inodes: huge, descriptorSize: 64},
		{name: "no inodes", blocks: 64, descriptorSize: 64},
		{name: "no descriptor size", blocks: 64, inodes: testInodeCount},
	} {
		t.Run(tt.name, func(t *testing.T) {
			le := binary.LittleEndian
			img := newTestImage(1024)
			img.fileSystem(t, 5, 0, blockMap(15, map[int]uint32{0: img.writeData(0, 1)}))
			// A large image: the content of a file is behind the metadata.
			img.data = append(img.data, bytes.Repeat([]byte{1}, 1<<20)...)
			sb := img.data[disklayout.SbOffset:]
			le.PutUint32(sb[0:], tt.inodes)
			le.PutUint32(sb[4:], tt.blocks)
			le.PutUint32(sb[96:], disklayout.SbDirentFileType|disklayout.SbExtents|disklayout.SbIs64Bit)
			le.PutUint16(sb[254:], tt.descriptorSize)
			le.PutUint32(sb[336:], tt.blocksHigh)
			// The upper half of the inode table block.
			le.PutUint32(img.block(img.firstDataBlock() + 1)[40:], 0)

			reader := &countingReader{Reader: bytes.NewReader(img.data)}
			fsys, err := ext.NewFS(reader)
			if err != nil {
				t.Fatalf("NewFS: %v", err)
			}
			if reader.n > 64*1024 {
				t.Errorf("NewFS read %d bytes", reader.n)
			}
			content, err := fs.ReadFile(fsys, testFileName)
			if err != nil || !bytes.Equal(content, img.fileBlock(0)[:5]) {
				t.Errorf("ReadFile = %q, %v", content, err)
			}
		})
	}
}
