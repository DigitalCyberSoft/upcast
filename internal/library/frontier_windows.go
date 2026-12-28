//go:build windows

package library

import (
	"errors"
	"os"
	"strings"
	"syscall"
	"unsafe"
)

// Windows has no SEEK_HOLE. The NTFS/ReFS equivalent is
// FSCTL_QUERY_ALLOCATED_RANGES, which lists the allocated (written) extents of
// a sparse file; the gaps between them are the holes. Torrent clients on
// Windows (libtorrent: Deluge, qBittorrent) mark their files sparse with
// FSCTL_SET_SPARSE when not preallocating, so an in-progress sequential
// download looks exactly like it does on Linux/macOS: an allocated leading
// run from byte 0, then a hole. A file without the sparse attribute reports
// one range covering the whole file (no hole evidence), matching the
// "preallocated / complete" case of the SEEK_HOLE probe.
const (
	fsctlQueryAllocatedRanges = 0x000940CF // CTL_CODE(FILE_DEVICE_FILE_SYSTEM, 51, METHOD_NEITHER, FILE_READ_DATA)
	fileAttributeSparseFile   = 0x00000200 // FILE_ATTRIBUTE_SPARSE_FILE
)

// allocatedRange mirrors FILE_ALLOCATED_RANGE_BUFFER (two LARGE_INTEGERs).
type allocatedRange struct {
	Offset int64
	Length int64
}

// openForQuery opens path for reading with full sharing (read, write AND
// delete), so the probe never blocks the download client that is writing,
// renaming or deleting the file while we hold the handle.
func openForQuery(path string) (syscall.Handle, error) {
	p, err := syscall.FullPath(path)
	if err != nil {
		return syscall.InvalidHandle, err
	}
	// MAX_PATH: past it CreateFileW needs the extended-length prefix (os.Open
	// does the same fix-up internally).
	if len(p) >= 248 && !strings.HasPrefix(p, `\\?\`) && !strings.HasPrefix(p, `\\.\`) {
		if strings.HasPrefix(p, `\\`) {
			p = `\\?\UNC\` + p[2:]
		} else {
			p = `\\?\` + p
		}
	}
	name, err := syscall.UTF16PtrFromString(p)
	if err != nil {
		return syscall.InvalidHandle, err
	}
	return syscall.CreateFile(name, syscall.GENERIC_READ,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
}

// forEachAllocatedRange calls fn for each allocated range within [0,size), in
// ascending offset order, until fn returns false. It fails when the file
// system does not support the query (FAT/exFAT, some network shares).
func forEachAllocatedRange(h syscall.Handle, size int64, fn func(allocatedRange) bool) error {
	var out [64]allocatedRange
	in := allocatedRange{Offset: 0, Length: size}
	for in.Length > 0 {
		var n uint32
		err := syscall.DeviceIoControl(h, fsctlQueryAllocatedRanges,
			(*byte)(unsafe.Pointer(&in)), uint32(unsafe.Sizeof(in)),
			(*byte)(unsafe.Pointer(&out[0])), uint32(unsafe.Sizeof(out)), &n, nil)
		more := errors.Is(err, syscall.ERROR_MORE_DATA)
		if err != nil && !more {
			return err
		}
		count := int(n / uint32(unsafe.Sizeof(out[0])))
		if more && count == 0 {
			return err // cannot make progress
		}
		for i := 0; i < count; i++ {
			if !fn(out[i]) {
				return nil
			}
		}
		if !more {
			return nil
		}
		last := out[count-1]
		next := last.Offset + last.Length
		in = allocatedRange{Offset: next, Length: size - next}
	}
	return nil
}

// leadingAllocatedRun returns the end of the allocated run starting at byte 0
// (0 when byte 0 is a hole), coalescing adjacent ranges.
func leadingAllocatedRun(h syscall.Handle, size int64) (int64, error) {
	var end int64
	err := forEachAllocatedRange(h, size, func(r allocatedRange) bool {
		if r.Offset > end {
			return false // first hole
		}
		if e := r.Offset + r.Length; e > end {
			end = e
		}
		return true
	})
	return end, err
}

// contiguousPrefix returns the leading contiguous written extent of a sparse
// file, floored to a whole-piece boundary (see frontier_linux.go for the full
// model). On Windows the first hole is the end of the allocated range that
// starts at byte 0, from FSCTL_QUERY_ALLOCATED_RANGES. ok=true only when a
// hole was actually found strictly below the file size.
func contiguousPrefix(path string, align int64) (prefix, size int64, ok bool) {
	if align <= 0 {
		align = DefaultFrontierAlign
	}
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return 0, 0, false
	}
	size = fi.Size()
	if size <= 0 {
		return 0, size, false
	}
	h, err := openForQuery(path)
	if err != nil {
		return 0, size, false
	}
	defer syscall.CloseHandle(h)
	hole, err := leadingAllocatedRun(h, size)
	if err != nil || hole <= 0 || hole >= size {
		return 0, size, false // no hole evidence (preallocated / complete)
	}
	prefix = (hole / align) * align
	if prefix > size {
		prefix = size
	}
	if prefix <= 0 {
		return 0, size, false
	}
	return prefix, size, true
}

// allocatedBytes sums the allocated ranges of [0,size).
func allocatedBytes(path string, size int64) (int64, bool) {
	h, err := openForQuery(path)
	if err != nil {
		return 0, false
	}
	defer syscall.CloseHandle(h)
	var total int64
	if err := forEachAllocatedRange(h, size, func(r allocatedRange) bool {
		end := r.Offset + r.Length
		if end > size {
			end = size
		}
		if end > r.Offset {
			total += end - r.Offset
		}
		return true
	}); err != nil {
		return 0, false
	}
	return total, true
}

// bytesOnDisk reports how many bytes of the file are actually allocated on
// disk: the sum of its allocated ranges (the whole size for a non-sparse
// file). ok=false when the file system cannot report it.
func bytesOnDisk(path string) (int64, bool) {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return 0, false
	}
	if fi.Size() <= 0 {
		return 0, true
	}
	return allocatedBytes(path, fi.Size())
}

// isSparse reports whether a file is sparse (has a hole below its size) - the
// Windows counterpart of sparse_unix.go's st_blocks check. Only files carrying
// FILE_ATTRIBUTE_SPARSE_FILE can have holes on NTFS/ReFS, so everything else
// is answered from the stat attributes without opening the file. (Comparing
// GetCompressedFileSize to the size would misreport NTFS-compressed complete
// files as sparse.)
func isSparse(path string) bool {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() <= 0 {
		return false
	}
	attr, ok := fi.Sys().(*syscall.Win32FileAttributeData)
	if !ok || attr.FileAttributes&fileAttributeSparseFile == 0 {
		return false
	}
	h, err := openForQuery(path)
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	size := fi.Size()
	var pos int64 // end of the allocated data seen so far
	hole := false
	if err := forEachAllocatedRange(h, size, func(r allocatedRange) bool {
		if r.Offset > pos {
			hole = true
			return false
		}
		if e := r.Offset + r.Length; e > pos {
			pos = e
		}
		return true
	}); err != nil {
		return false
	}
	return hole || pos < size
}
