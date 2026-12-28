package ext

import (
	"strings"

	"golang.org/x/xerrors"

	"github.com/asalih/go-ext/syserror"
)

// symlink represents a symlink inode.
//
// +stateify savable
type symlink struct {
	inode  inode
	target string // immutable

	// err is returned when the symlink is read. The other files of its folder
	// stay readable when the target is damaged.
	err error
}

// newSymlink is the symlink constructor. It reads out the symlink target from
// the inode (however it might have been stored).
func newSymlink(args inodeArgs) *symlink {
	target, err := readSymlinkTarget(args)
	file := &symlink{target: string(target), err: err}
	file.inode.init(args, file)
	return file
}

func readSymlinkTarget(args inodeArgs) ([]byte, error) {
	// If the symlink target is lesser than 60 bytes, its stores in inode.Data().
	// Otherwise either extents or block maps will be used to store the link.
	size := args.diskInode.Size()
	if size < 60 {
		return args.diskInode.Data()[:size], nil
	}
	if size > args.blkSize {
		return nil, xerrors.Errorf("invalid symlink size %d of inode %d: %w", size, args.inodeNum, syserror.EIO)
	}

	// Create a regular file out of this inode and read out the target.
	regFile, err := newRegularFile(args)
	if err != nil {
		return nil, err
	}
	link := make([]byte, size)
	if n, err := regFile.impl.ReadAt(link, 0); uint64(n) < size {
		return nil, xerrors.Errorf("failed to read the symlink target of inode %d (%v): %w", args.inodeNum, err, syserror.EIO)
	}
	return link, nil
}

func (in *inode) isSymlink() bool {
	_, ok := in.impl.(*symlink)
	return ok
}

func (f *symlink) ReadAt(p []byte, off int64) (n int, err error) {
	if f.err != nil {
		return 0, f.err
	}
	r := strings.NewReader(f.target)
	return r.ReadAt(p, off)
}
