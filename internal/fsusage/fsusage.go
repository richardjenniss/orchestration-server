// Package fsusage reads how full a file system is from its own records on the
// drive. Nothing is mounted and nothing is written, so it also works while a VM
// has the drive. What the system there hasn't written yet is missing then.
package fsusage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/bits"
)

var (
	le = binary.LittleEndian
	be = binary.BigEndian

	// ErrUnknown is for a file system that this package can't read.
	ErrUnknown = errors.New("its file system is not known")

	errDamaged = errors.New("its file system is damaged")
)

var readers = map[string]func(io.ReaderAt) (total, used uint64, err error){
	"ext2": ext, "ext3": ext, "ext4": ext, "ntfs": ntfs, "vfat": fat, "exfat": exfat, "xfs": xfs, "btrfs": btrfs,
}

// Known tells whether Read can read this kind, as blkid calls it.
func Known(kind string) bool { return readers[kind] != nil }

// Read returns the size of a file system and how much of it is used, in bytes.
func Read(r io.ReaderAt, kind string) (total, used uint64, err error) {
	f := readers[kind]
	if f == nil {
		return 0, 0, ErrUnknown
	}
	if total, used, err = f(r); err != nil {
		return 0, 0, err
	}
	if total == 0 || used > total {
		return 0, 0, errDamaged
	}
	return total, used, nil
}

func block(r io.ReaderAt, at uint64, n int) ([]byte, error) {
	if at > 1<<62 {
		return nil, errDamaged
	}
	b := make([]byte, n)
	if got, err := r.ReadAt(b, int64(at)); got < n {
		if err == nil || errors.Is(err, io.EOF) {
			err = errDamaged
		}
		return nil, err
	}
	return b, nil
}

// each calls f for the n bytes from at on, in pieces.
func each(r io.ReaderAt, at, n uint64, f func([]byte)) error {
	const step = 1 << 20
	for n > 0 {
		k := min(n, step)
		b, err := block(r, at, int(k))
		if err != nil {
			return err
		}
		f(b)
		at, n = at+k, n-k
	}
	return nil
}

// ext reads the free blocks of each group, because the sum in the first block
// of the file system is only right after it was closed properly.
func ext(r io.ReaderAt) (total, used uint64, err error) {
	s, err := block(r, 1024, 1024)
	if err != nil {
		return 0, 0, err
	}
	if le.Uint16(s[0x38:]) != 0xef53 || le.Uint32(s[0x18:]) > 6 {
		return 0, 0, errDamaged
	}
	const metaBG, wide, bigalloc = 0x10, 0x80, 0x200
	size := uint64(1024) << le.Uint32(s[0x18:])
	incompat, ro := le.Uint32(s[0x60:]), le.Uint32(s[0x64:])
	blocks, free := uint64(le.Uint32(s[4:])), uint64(le.Uint32(s[0xc:]))
	desc := uint64(32)
	if incompat&wide != 0 {
		blocks |= uint64(le.Uint32(s[0x150:])) << 32
		free |= uint64(le.Uint32(s[0x158:])) << 32
		if n := uint64(le.Uint16(s[0xfe:])); n >= 64 && n <= size {
			desc = n
		}
	}
	ratio := uint64(1)
	if c := le.Uint32(s[0x1c:]); ro&bigalloc != 0 && c >= le.Uint32(s[0x18:]) && c-le.Uint32(s[0x18:]) < 20 {
		ratio = 1 << (c - le.Uint32(s[0x18:]))
	}
	first, per := uint64(le.Uint32(s[0x14:])), uint64(le.Uint32(s[0x20:]))
	if per == 0 || blocks <= first || blocks > 1<<50 {
		return 0, 0, errDamaged
	}
	if incompat&metaBG == 0 {
		groups := (blocks - first + per - 1) / per
		sum := uint64(0)
		// A group never crosses a piece, because both are powers of two.
		err := each(r, (first+1)*size, groups*desc, func(b []byte) {
			for ; uint64(len(b)) >= desc; b = b[desc:] {
				sum += uint64(le.Uint16(b[0xc:]))
				if desc >= 64 {
					sum += uint64(le.Uint16(b[0x2c:])) << 16
				}
			}
		})
		if err != nil {
			return 0, 0, err
		}
		free = sum * ratio
	}
	return blocks * size, (blocks - min(free, blocks)) * size, nil
}

// ntfs counts the bits of $Bitmap, the file with one bit for each cluster.
func ntfs(r io.ReaderAt) (total, used uint64, err error) {
	s, err := block(r, 0, 512)
	if err != nil {
		return 0, 0, err
	}
	if string(s[3:7]) != "NTFS" {
		return 0, 0, errDamaged
	}
	sector := uint64(le.Uint16(s[0xb:]))
	per := uint64(s[0xd])
	if per > 128 { // 2 to the power of its negative
		per = 1 << min(256-per, 20)
	}
	cluster, sectors := sector*per, le.Uint64(s[0x28:])
	if sector < 512 || sector > 4096 || sector%512 != 0 || per == 0 || per&(per-1) != 0 || sectors == 0 || sectors > 1<<54 {
		return 0, 0, errDamaged
	}
	rec := uint64(1) << min(-int(int8(s[0x40]))&0x3f, 20)
	if n := int8(s[0x40]); n > 0 {
		rec = uint64(n) * cluster
	}
	if rec < 512 || rec > 1<<20 {
		return 0, 0, errDamaged
	}
	b, err := block(r, le.Uint64(s[0x30:])*cluster+6*rec, int(rec))
	if err != nil {
		return 0, 0, err
	}
	if string(b[:4]) != "FILE" {
		return 0, 0, errDamaged
	}
	// The last two bytes of each sector are kept elsewhere, to notice a half written record.
	at, n := int(le.Uint16(b[4:])), int(le.Uint16(b[6:]))
	if at+2*n > len(b) {
		return 0, 0, errDamaged
	}
	for i := 1; i < n && i*512 <= len(b); i++ {
		copy(b[i*512-2:], b[at+2*i:at+2*i+2])
	}
	clusters := sectors / per
	for p := int(le.Uint16(b[0x14:])); p+0x40 <= len(b); {
		kind, size := le.Uint32(b[p:]), int(le.Uint32(b[p+4:]))
		if kind == 0xffffffff || size < 0x18 || p+size > len(b) {
			break
		}
		if kind != 0x80 || b[p+9] != 0 {
			p += size
			continue
		}
		a := b[p : p+size]
		set, left := uint64(0), clusters
		count := func(b []byte) {
			for len(b) >= 8 && left >= 64 {
				set += uint64(bits.OnesCount64(le.Uint64(b)))
				b, left = b[8:], left-64
			}
			for _, x := range b {
				if left < 8 { // bits behind the end are set
					x &= 1<<left - 1
				}
				set += uint64(bits.OnesCount8(x))
				left -= min(left, 8)
			}
		}
		if a[8] == 0 { // small enough to be in the record itself
			from, n := int(le.Uint16(a[0x14:])), int(le.Uint32(a[0x10:]))
			if n < 0 || from+n > len(a) {
				return 0, 0, errDamaged
			}
			count(a[from : from+n])
		} else if err := runs(r, a, cluster, count); err != nil {
			return 0, 0, err
		}
		if left > 0 {
			return 0, 0, errDamaged
		}
		return clusters * cluster, set * cluster, nil
	}
	return 0, 0, errDamaged
}

// runs reads the content of an attribute, which is a list of places on the drive.
func runs(r io.ReaderAt, a []byte, cluster uint64, f func([]byte)) error {
	if len(a) < 0x40 {
		return errDamaged
	}
	p, left, at := int(le.Uint16(a[0x20:])), le.Uint64(a[0x30:]), int64(0)
	for left > 0 {
		if p >= len(a) || a[p] == 0 {
			return errDamaged
		}
		n, o := int(a[p]&15), int(a[p]>>4)
		p++
		if n == 0 || n > 8 || o == 0 || o > 8 || p+n+o > len(a) {
			return errDamaged
		}
		count, move := uint64(0), int64(int8(a[p+n+o-1]))
		for i := n - 1; i >= 0; i-- {
			count = count<<8 | uint64(a[p+i])
		}
		for i := o - 2; i >= 0; i-- {
			move = move<<8 | int64(a[p+n+i])
		}
		p += n + o
		at += move
		if at < 0 || count == 0 || count > 1<<40 {
			return errDamaged
		}
		k := min(left, count*cluster)
		if err := each(r, uint64(at)*cluster, k, f); err != nil {
			return err
		}
		left -= k
	}
	return nil
}

// fat counts the free entries of the table. The number that FAT32 keeps for
// that is often wrong.
func fat(r io.ReaderAt) (total, used uint64, err error) {
	s, err := block(r, 0, 512)
	if err != nil {
		return 0, 0, err
	}
	sector, per := uint64(le.Uint16(s[0xb:])), uint64(s[0xd])
	reserved, tables, root := uint64(le.Uint16(s[0xe:])), uint64(s[0x10]), uint64(le.Uint16(s[0x11:]))
	sectors, length := uint64(le.Uint16(s[0x13:])), uint64(le.Uint16(s[0x16:]))
	if sectors == 0 {
		sectors = uint64(le.Uint32(s[0x20:]))
	}
	if length == 0 {
		length = uint64(le.Uint32(s[0x24:]))
	}
	if sector < 512 || sector > 4096 || per == 0 || tables == 0 || reserved == 0 {
		return 0, 0, errDamaged
	}
	start := reserved + tables*length + (root*32+sector-1)/sector
	if sectors <= start {
		return 0, 0, errDamaged
	}
	clusters := (sectors - start) / per
	width := uint64(32)
	if clusters < 4085 {
		width = 12
	} else if clusters < 65525 {
		width = 16
	}
	n := ((clusters+2)*width + 7) / 8
	if n > length*sector {
		return 0, 0, errDamaged
	}
	free, i := uint64(0), uint64(0)
	var odd []byte // the whole table of FAT12
	err = each(r, reserved*sector, n, func(b []byte) {
		switch width {
		case 32:
			for ; len(b) >= 4; b, i = b[4:], i+1 {
				if i > 1 && le.Uint32(b)&0x0fffffff == 0 {
					free++
				}
			}
		case 16:
			for ; len(b) >= 2; b, i = b[2:], i+1 {
				if i > 1 && le.Uint16(b) == 0 {
					free++
				}
			}
		default:
			odd = append(odd, b...)
		}
	})
	if err != nil {
		return 0, 0, err
	}
	if width == 12 {
		odd = append(odd, 0)
		for i := uint64(2); i < clusters+2; i++ {
			x := le.Uint16(odd[i*3/2:])
			if i%2 == 1 {
				x >>= 4
			}
			if x&0xfff == 0 {
				free++
			}
		}
	}
	size := sector * per
	return clusters * size, (clusters - free) * size, nil
}

// exfat counts the bits of its bitmap, which the root folder names first.
func exfat(r io.ReaderAt) (total, used uint64, err error) {
	s, err := block(r, 0, 512)
	if err != nil {
		return 0, 0, err
	}
	if string(s[3:11]) != "EXFAT   " || s[0x6c] < 9 || s[0x6c] > 12 || s[0x6d] > 25-s[0x6c] {
		return 0, 0, errDamaged
	}
	sector, size := uint64(1)<<s[0x6c], uint64(1)<<(s[0x6c]+s[0x6d])
	heap, clusters := uint64(le.Uint32(s[0x58:]))*sector, uint64(le.Uint32(s[0x5c:]))
	where := func(c uint32) uint64 { return heap + (uint64(c)-2)*size }
	root := le.Uint32(s[0x60:])
	if root < 2 || clusters == 0 {
		return 0, 0, errDamaged
	}
	dir, err := block(r, where(root), int(min(size, 64<<10)))
	if err != nil {
		return 0, 0, err
	}
	for ; len(dir) >= 32 && dir[0] != 0; dir = dir[32:] {
		if dir[0] != 0x81 || dir[1]&1 != 0 {
			continue
		}
		first := le.Uint32(dir[20:])
		if first < 2 || le.Uint64(dir[24:]) < (clusters+7)/8 {
			return 0, 0, errDamaged
		}
		set, left := uint64(0), clusters
		// It is made with the file system, in one piece.
		err := each(r, where(first), (clusters+7)/8, func(b []byte) {
			for _, x := range b {
				if left < 8 {
					x &= 1<<left - 1
				}
				set += uint64(bits.OnesCount8(x))
				left -= min(left, 8)
			}
		})
		return clusters * size, set * size, err
	}
	return 0, 0, errDamaged
}

// xfs adds up what each of its groups has free. Like ext, the sum in the first
// block is only right after it was closed properly.
func xfs(r io.ReaderAt) (total, used uint64, err error) {
	s, err := block(r, 0, 512)
	if err != nil {
		return 0, 0, err
	}
	if string(s[:4]) != "XFSB" {
		return 0, 0, errDamaged
	}
	size, blocks, log := uint64(be.Uint32(s[4:])), be.Uint64(s[8:]), uint64(be.Uint32(s[0x60:]))
	per, groups, sector := uint64(be.Uint32(s[0x54:])), uint64(be.Uint32(s[0x58:])), uint64(be.Uint16(s[0x66:]))
	if be.Uint64(s[0x30:]) == 0 {
		log = 0 // its log is on another drive
	}
	if size < 512 || size > 64<<10 || per == 0 || groups == 0 || groups > 1<<20 || sector < 512 || sector > 32<<10 || blocks > 1<<50 || log >= blocks {
		return 0, 0, errDamaged
	}
	free := uint64(0)
	for g := range groups {
		b, err := block(r, g*per*size+sector, 64)
		if err != nil {
			return 0, 0, err
		}
		if string(b[:4]) != "XAGF" {
			return 0, 0, errDamaged
		}
		// Free blocks, those set aside for its lists, and those that the lists of free space use.
		free += uint64(be.Uint32(b[0x34:])) + uint64(be.Uint32(b[0x30:])) + uint64(be.Uint32(b[0x3c:]))
	}
	return (blocks - log) * size, (blocks - log - min(free, blocks-log)) * size, nil
}

// btrfs has the number in its first block.
func btrfs(r io.ReaderAt) (total, used uint64, err error) {
	s, err := block(r, 64<<10, 4096)
	if err != nil {
		return 0, 0, err
	}
	if !bytes.Equal(s[0x40:0x48], []byte("_BHRfS_M")) {
		return 0, 0, errDamaged
	}
	if n := le.Uint64(s[0x88:]); n > 1 {
		return 0, 0, fmt.Errorf("it is spread over %d drives", n)
	}
	return le.Uint64(s[0x70:]), le.Uint64(s[0x78:]), nil
}
