#!/bin/sh
# Regenerates testdata/ext4.img.gz, the ext4 fixture used by fs_test.go.
#
# The fixture contains:
#   - /system/dev-virtio\x2dports-org.qemu.guest_agent.0.device.wants
#     a directory with a literal backslash in its name (systemd-escaped
#     unit name), holding child.txt - regression fixture for backslash
#     filename handling.
#   - /htree: a directory with 1000 files, large enough that the kernel
#     converts it to a hash tree (dir_index) directory.
#
# Requires Docker (loop-mounting an ext4 image needs a privileged Linux
# container). Run from the repository root:
#
#   sh testdata/gen_fixture.sh
set -eu

cd "$(dirname "$0")"

# ubuntu base image ships e2fsprogs, so no package install is needed. The
# backing file lives on tmpfs (/dev/shm): loop-mounting a file stored on the
# container overlayfs can fail with EIO.
docker run --rm --privileged -v "$PWD:/out" ubuntu:24.04 bash -euc '
	dd if=/dev/zero of=/dev/shm/ext4.img bs=1M count=16 status=none
	mkfs.ext4 -q -N 4096 -O dir_index /dev/shm/ext4.img

	mkdir /mnt/fixture
	mount -o loop /dev/shm/ext4.img /mnt/fixture

	mkdir /mnt/fixture/system
	mkdir "/mnt/fixture/system/dev-virtio\x2dports-org.qemu.guest_agent.0.device.wants"
	printf "backslash dir child\n" \
		> "/mnt/fixture/system/dev-virtio\x2dports-org.qemu.guest_agent.0.device.wants/child.txt"
	printf "plain file\n" > /mnt/fixture/system/plain.txt

	mkdir /mnt/fixture/htree
	for i in $(seq -w 0 999); do
		echo "$i" > "/mnt/fixture/htree/f$i"
	done

	umount /mnt/fixture

	echo "--- htree inode flags (expect 0x1000 EXT4_INDEX_FL set) ---"
	debugfs -R "stat /htree" /dev/shm/ext4.img 2>/dev/null | head -2

	gzip -9 -c /dev/shm/ext4.img > /out/ext4.img.gz
'

echo "wrote $(pwd)/ext4.img.gz"
