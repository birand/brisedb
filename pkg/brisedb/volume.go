package brisedb

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/birand/brisedb/internal/storagequota"
)

// DefaultMaxVolumeSize is 2 GiB — a new volume file is created in the same
// drive once the active one reaches this size.
const DefaultMaxVolumeSize uint64 = 2 * 1024 * 1024 * 1024

const maxStreamPayloadSize = math.MaxInt64 - 8 // leave room for the record header

// ErrStorageQuota is returned when an append would exceed a volume storage quota.
var ErrStorageQuota = storagequota.ErrExceeded

var errVolumeRollback = errors.New("volume append rollback failed")

// NeedleAddr locates a value blob within a volume file.
type NeedleAddr struct {
	VolumeID uint32
	Offset   uint64
	Size     uint64
	Checksum uint64 // CRC32C plus one; zero for records written without a checksum
}

// VolumeInfo describes one volume file for stats / inspection.
type VolumeInfo struct {
	VolumeID uint32
	Drive    string
	Path     string
	Size     uint64 // current byte count (including headers)
}

// volume is an append-only binary file that stores raw value blobs.
//
// On-disk format per entry:
//
//	[8-byte big-endian payload size][payload bytes]
//
// The caller stores (VolumeID, Offset, Size) in the WAL index.
// On read: seek to Offset, verify size header, return payload.
type volume struct {
	id              uint32
	drive           string // parent drive directory (for stats)
	path            string
	mu              sync.Mutex
	f               *os.File
	end             uint64 // next-write byte offset
	appendErr       error  // a failed rollback makes the append position unreliable
	directorySynced bool
}

func openVolume(id uint32, drive, path string) (*volume, error) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_RDWR, privateFileMode)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &volume{id: id, drive: drive, path: path, f: f, end: uint64(info.Size())}, nil
}

func (v *volume) write(data []byte) (NeedleAddr, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	if v.appendErr != nil {
		return NeedleAddr{}, v.appendErr
	}
	offset := v.end
	var hdr [8]byte
	binary.BigEndian.PutUint64(hdr[:], uint64(len(data)))
	if _, err := v.f.Write(hdr[:]); err != nil {
		return NeedleAddr{}, v.rollbackAppend(fmt.Errorf("volume %d: write header: %w", v.id, err))
	}
	if _, err := v.f.Write(data); err != nil {
		return NeedleAddr{}, v.rollbackAppend(fmt.Errorf("volume %d: write data: %w", v.id, err))
	}
	v.end += 8 + uint64(len(data))
	return NeedleAddr{VolumeID: v.id, Offset: offset, Size: uint64(len(data))}, nil
}

// writeStream streams size bytes from r into the volume without buffering the
// payload in RAM. The caller must know the exact size in advance so the 8-byte
// length header can be written first.
func (v *volume) writeStream(r io.Reader, size int64) (NeedleAddr, error) {
	if size < 0 || size > maxStreamPayloadSize {
		return NeedleAddr{}, fmt.Errorf("volume %d: invalid stream size %d", v.id, size)
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	if v.appendErr != nil {
		return NeedleAddr{}, v.appendErr
	}
	offset := v.end
	var hdr [8]byte
	binary.BigEndian.PutUint64(hdr[:], uint64(size))
	if _, err := v.f.Write(hdr[:]); err != nil {
		return NeedleAddr{}, v.rollbackAppend(fmt.Errorf("volume %d: write header: %w", v.id, err))
	}
	n, err := io.Copy(v.f, io.LimitReader(r, size))
	if err != nil {
		return NeedleAddr{}, v.rollbackAppend(fmt.Errorf("volume %d: stream data: %w", v.id, err))
	}
	if n != size {
		return NeedleAddr{}, v.rollbackAppend(fmt.Errorf("volume %d: expected %d bytes, read %d", v.id, size, n))
	}
	// Probe for extra bytes without writing beyond the reserved space.
	extra, err := io.Copy(io.Discard, io.LimitReader(r, 1))
	if err != nil {
		return NeedleAddr{}, v.rollbackAppend(fmt.Errorf("volume %d: check stream length: %w", v.id, err))
	}
	if extra != 0 {
		return NeedleAddr{}, v.rollbackAppend(fmt.Errorf("volume %d: stream exceeds declared size %d", v.id, size))
	}
	v.end += 8 + uint64(size)
	return NeedleAddr{VolumeID: v.id, Offset: offset, Size: uint64(size)}, nil
}

// rollbackAppend runs with v.mu held. O_APPEND makes the next write use the
// truncated end of the file.
func (v *volume) rollbackAppend(writeErr error) error {
	if err := v.f.Truncate(int64(v.end)); err != nil {
		v.appendErr = fmt.Errorf("volume %d: rollback append at %d: %w", v.id, v.end, err)
		return errors.Join(writeErr, v.appendErr, errVolumeRollback)
	}
	return writeErr
}

func (v *volume) read(addr NeedleAddr) ([]byte, error) {
	if addr.Offset > math.MaxInt64-8 || addr.Size > math.MaxInt64-8-addr.Offset || addr.Size > math.MaxInt-8 {
		return nil, fmt.Errorf("volume %d: invalid blob address", v.id)
	}
	// Preserve the single-pread path for small values. For larger addresses,
	// verify the on-disk record and file bounds before allocating the payload.
	if addr.Size > 64<<10 {
		reader, err := v.openBlob(addr)
		if err != nil {
			return nil, err
		}
		data := make([]byte, addr.Size)
		if _, err := io.ReadFull(reader, data); err != nil {
			return nil, fmt.Errorf("volume %d: read blob: %w", v.id, err)
		}
		return data, nil
	}
	// Single pread: read header + payload in one call.
	// addr.Size is trusted from the hash index (written atomically on Set),
	// so we don't need a separate header read.  We still verify the header
	// to detect file corruption.
	buf := make([]byte, 8+addr.Size)
	if _, err := v.f.ReadAt(buf, int64(addr.Offset)); err != nil {
		return nil, fmt.Errorf("volume %d: read at %d: %w", v.id, addr.Offset, err)
	}
	if size := binary.BigEndian.Uint64(buf[:8]); size != addr.Size {
		return nil, fmt.Errorf("volume %d: size mismatch at %d: index=%d file=%d",
			v.id, addr.Offset, addr.Size, size)
	}
	return buf[8:], nil
}

func (v *volume) readRange(addr NeedleAddr, start, length uint64) ([]byte, error) {
	if length > math.MaxInt {
		return nil, fmt.Errorf("volume %d: blob address exceeds supported range", v.id)
	}
	reader, err := v.blobSection(addr, start, length)
	if err != nil {
		return nil, err
	}
	if length > 64<<10 {
		if err := v.checkBlobExtent(addr); err != nil {
			return nil, err
		}
	}
	data := make([]byte, length)
	if _, err := io.ReadFull(reader, data); err != nil {
		return nil, fmt.Errorf("volume %d: read blob range: %w", v.id, err)
	}
	return data, nil
}

func (v *volume) blobSection(addr NeedleAddr, start, length uint64) (*io.SectionReader, error) {
	if addr.Offset > math.MaxInt64-8 || addr.Size > math.MaxInt64-8-addr.Offset {
		return nil, fmt.Errorf("volume %d: blob address exceeds supported range", v.id)
	}
	var header [8]byte
	if _, err := v.f.ReadAt(header[:], int64(addr.Offset)); err != nil {
		return nil, fmt.Errorf("volume %d: read blob header: %w", v.id, err)
	}
	if size := binary.BigEndian.Uint64(header[:]); size != addr.Size {
		return nil, fmt.Errorf("volume %d: size mismatch at %d: index=%d file=%d", v.id, addr.Offset, addr.Size, size)
	}
	return io.NewSectionReader(v.f, int64(addr.Offset+8+start), int64(length)), nil
}

func (v *volume) size() uint64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.end
}

func (v *volume) close() error { return v.f.Close() }

func (v *volume) sync() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.f.Sync(); err != nil {
		return err
	}
	if !v.directorySynced {
		if err := syncDirectory(v.drive); err != nil {
			return err
		}
		v.directorySynced = true
	}
	return nil
}

// ------------------------------------------------------------------ //
// VolumeManager
// ------------------------------------------------------------------ //

// VolumeManager manages volume files spread across one or more drive
// directories. Writes are distributed across drives in round-robin order.
// When the active volume for a drive reaches maxVolumeSize, a new volume
// file is created in that drive automatically.
type VolumeManager struct {
	mu            sync.Mutex
	drives        []string           // ordered list of drive directories
	volumes       map[uint32]*volume // all known volumes, keyed by ID
	driveCurrent  []*volume          // active write volume per drive
	driveIdx      int                // next drive index for round-robin
	nextID        uint32
	maxVolumeSize uint64
	quota         *storagequota.Quota
}

// NewVolumeManager opens (or creates) volumes in each drive directory.
// drives must contain at least one entry. Exported for use by external
// tools such as the standalone volume server binary.
func NewVolumeManager(drives []string, maxVolumeSize uint64) (*VolumeManager, error) {
	return newVolumeManager(drives, maxVolumeSize)
}

// newVolumeManager is the internal constructor.
func newVolumeManager(drives []string, maxVolumeSize uint64) (*VolumeManager, error) {
	return NewVolumeManagerWithQuota(drives, maxVolumeSize, 0)
}

// NewVolumeManagerWithQuota caps physical volume bytes across drives.
// A zero maxStorageBytes disables the quota.
func NewVolumeManagerWithQuota(drives []string, maxVolumeSize, maxStorageBytes uint64) (*VolumeManager, error) {
	if maxVolumeSize == 0 {
		maxVolumeSize = DefaultMaxVolumeSize
	}

	vm := &VolumeManager{
		drives:        drives,
		volumes:       make(map[uint32]*volume),
		driveCurrent:  make([]*volume, len(drives)),
		maxVolumeSize: maxVolumeSize,
		quota:         storagequota.New(maxStorageBytes),
	}

	// Scan each drive for existing volume files and open them.
	for di, dir := range drives {
		if err := makeDurableDir(dir); err != nil {
			return nil, fmt.Errorf("create drive dir %s: %w", dir, err)
		}

		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, fmt.Errorf("read drive dir %s: %w", dir, err)
		}

		// Collect and sort volume files so we open them in ID order.
		var volFiles []string
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "vol-") && strings.HasSuffix(e.Name(), ".data") {
				volFiles = append(volFiles, e.Name())
			}
		}
		sort.Strings(volFiles)

		var lastVol *volume
		for _, name := range volFiles {
			var id uint32
			if _, err := fmt.Sscanf(name, "vol-%d.data", &id); err != nil {
				continue
			}
			path := filepath.Join(dir, name)
			v, err := openVolume(id, dir, path)
			if err != nil {
				return nil, fmt.Errorf("open volume %s: %w", path, err)
			}
			vm.volumes[id] = v
			vm.quota.AddExisting(v.end)
			if id >= vm.nextID {
				vm.nextID = id + 1
			}
			lastVol = v
		}
		vm.driveCurrent[di] = lastVol // may be nil if drive is empty
	}

	// Ensure every drive has at least one active volume.
	for di, dir := range drives {
		if vm.driveCurrent[di] == nil {
			v, err := vm.createVolume(di, dir)
			if err != nil {
				return nil, err
			}
			vm.driveCurrent[di] = v
		}
	}

	return vm, nil
}

// createVolume allocates a new volume file in dir. Caller must hold vm.mu
// OR be in single-threaded init.
func (vm *VolumeManager) createVolume(driveIdx int, dir string) (*volume, error) {
	id := vm.nextID
	vm.nextID++
	path := filepath.Join(dir, fmt.Sprintf("vol-%06d.data", id))
	v, err := openVolume(id, dir, path)
	if err != nil {
		return nil, fmt.Errorf("create volume %s: %w", path, err)
	}
	vm.volumes[id] = v
	vm.quota.AddExisting(v.end)
	vm.driveCurrent[driveIdx] = v
	return v, nil
}

// EnsureVolume opens volume id if not already loaded (used during WAL replay).
// It searches all known drives for the file.
func (vm *VolumeManager) EnsureVolume(id uint32) error {
	vm.mu.Lock()
	defer vm.mu.Unlock()

	if _, ok := vm.volumes[id]; ok {
		return nil
	}
	for _, dir := range vm.drives {
		path := filepath.Join(dir, fmt.Sprintf("vol-%06d.data", id))
		if _, err := os.Stat(path); err == nil {
			v, err := openVolume(id, dir, path)
			if err != nil {
				return err
			}
			vm.volumes[id] = v
			vm.quota.AddExisting(v.end)
			if id >= vm.nextID {
				vm.nextID = id + 1
			}
			return nil
		}
	}
	return fmt.Errorf("volume %d not found in any drive", id)
}

// WriteToVolume appends data to a specific volume identified by id.
// The volume is opened (or created in the first drive) if not already loaded.
// This is used by VolumePool to write to a group-assigned volume ID so that
// all replica members maintain identical byte sequences and offsets.
func (vm *VolumeManager) WriteToVolume(id uint32, data []byte) (_ NeedleAddr, err error) {
	reserved := 8 + uint64(len(data))
	if err := vm.quota.Reserve(reserved); err != nil {
		return NeedleAddr{}, err
	}
	defer vm.releaseFailedAppend(reserved, &err)
	vm.mu.Lock()
	v, ok := vm.volumes[id]
	if !ok {
		// Create the volume in the primary (first) drive.
		dir := vm.drives[0]
		path := filepath.Join(dir, fmt.Sprintf("vol-%06d.data", id))
		newV, err := openVolume(id, dir, path)
		if err != nil {
			vm.mu.Unlock()
			return NeedleAddr{}, fmt.Errorf("WriteToVolume create %d: %w", id, err)
		}
		vm.volumes[id] = newV
		vm.quota.AddExisting(newV.end)
		if id >= vm.nextID {
			vm.nextID = id + 1
		}
		v = newV
		if err := vm.quota.Check(0); err != nil {
			vm.mu.Unlock()
			return NeedleAddr{}, err
		}
	}
	vm.mu.Unlock()
	return v.write(data)
}

// Write appends data to the next available drive's active volume,
// rotating to a new volume file if the current one is full.
func (vm *VolumeManager) Write(data []byte) (_ NeedleAddr, err error) {
	reserved := 8 + uint64(len(data))
	if err := vm.quota.Reserve(reserved); err != nil {
		return NeedleAddr{}, err
	}
	defer vm.releaseFailedAppend(reserved, &err)
	vm.mu.Lock()

	// Round-robin drive selection
	di := vm.driveIdx % len(vm.drives)
	vm.driveIdx++

	v := vm.driveCurrent[di]

	// Rotate to a new volume if current one has reached its size limit
	if v.size() >= vm.maxVolumeSize {
		newV, err := vm.createVolume(di, vm.drives[di])
		if err != nil {
			vm.mu.Unlock()
			return NeedleAddr{}, err
		}
		v = newV
		if err := vm.quota.Check(0); err != nil {
			vm.mu.Unlock()
			return NeedleAddr{}, err
		}
	}

	vm.mu.Unlock()
	return v.write(data)
}

// WriteStream streams size bytes from r into the next available drive volume.
// The caller must supply the exact Content-Length so the header can be written
// before the payload arrives. For unknown sizes, buffer first and use Write.
func (vm *VolumeManager) WriteStream(r io.Reader, size int64) (_ NeedleAddr, err error) {
	if size < 0 || size > maxStreamPayloadSize {
		return NeedleAddr{}, fmt.Errorf("invalid stream size %d", size)
	}
	reserved := 8 + uint64(size)
	if err := vm.quota.Reserve(reserved); err != nil {
		return NeedleAddr{}, err
	}
	defer vm.releaseFailedAppend(reserved, &err)
	vm.mu.Lock()

	di := vm.driveIdx % len(vm.drives)
	vm.driveIdx++

	v := vm.driveCurrent[di]

	if v.size() >= vm.maxVolumeSize {
		newV, err := vm.createVolume(di, vm.drives[di])
		if err != nil {
			vm.mu.Unlock()
			return NeedleAddr{}, err
		}
		v = newV
		if err := vm.quota.Check(0); err != nil {
			vm.mu.Unlock()
			return NeedleAddr{}, err
		}
	}

	vm.mu.Unlock()
	return v.writeStream(r, size)
}

func (vm *VolumeManager) releaseFailedAppend(reserved uint64, err *error) {
	if *err != nil && !errors.Is(*err, errVolumeRollback) {
		vm.quota.Release(reserved)
	}
}

// Read retrieves a blob by its needle address.
func (vm *VolumeManager) Read(addr NeedleAddr) ([]byte, error) {
	v, err := vm.volumeForRead(addr.VolumeID)
	if err != nil {
		return nil, err
	}
	return v.read(addr)
}

// ReadRange retrieves exactly length bytes from start within the blob.
func (vm *VolumeManager) ReadRange(addr NeedleAddr, start, length uint64) ([]byte, error) {
	if start > addr.Size || length > addr.Size-start {
		return nil, fmt.Errorf("blob range exceeds size %d", addr.Size)
	}
	v, err := vm.volumeForRead(addr.VolumeID)
	if err != nil {
		return nil, err
	}
	return v.readRange(addr, start, length)
}

// OpenBlob returns an independent reader over an append-only volume record.
// The VolumeManager must remain open while the reader is in use.
func (vm *VolumeManager) OpenBlob(addr NeedleAddr) (*io.SectionReader, error) {
	v, err := vm.volumeForRead(addr.VolumeID)
	if err != nil {
		return nil, err
	}
	return v.openBlob(addr)
}

func (v *volume) openBlob(addr NeedleAddr) (*io.SectionReader, error) {
	reader, err := v.blobSection(addr, 0, addr.Size)
	if err != nil {
		return nil, err
	}
	if err := v.checkBlobExtent(addr); err != nil {
		return nil, err
	}
	return reader, nil
}

func (v *volume) checkBlobExtent(addr NeedleAddr) error {
	info, err := v.f.Stat()
	if err != nil {
		return err
	}
	if uint64(info.Size()) < addr.Offset+8+addr.Size {
		return fmt.Errorf("volume %d: truncated blob at %d", addr.VolumeID, addr.Offset)
	}
	return nil
}

func (vm *VolumeManager) volumeForRead(id uint32) (*volume, error) {
	vm.mu.Lock()
	v, ok := vm.volumes[id]
	vm.mu.Unlock()

	if !ok {
		// Try to open it (handles volumes created by other processes / after restart)
		if err := vm.EnsureVolume(id); err != nil {
			return nil, err
		}
		vm.mu.Lock()
		v = vm.volumes[id]
		vm.mu.Unlock()
	}
	return v, nil
}

// SyncVolume persists previously appended data and the volume's directory entry.
func (vm *VolumeManager) SyncVolume(id uint32) error {
	v, err := vm.volumeForRead(id)
	if err != nil {
		return err
	}
	if err := v.sync(); err != nil {
		return fmt.Errorf("sync volume %d: %w", id, err)
	}
	return nil
}

// Stats returns a snapshot of all open volumes for monitoring.
func (vm *VolumeManager) Stats() []VolumeInfo {
	vm.mu.Lock()
	defer vm.mu.Unlock()

	infos := make([]VolumeInfo, 0, len(vm.volumes))
	for id, v := range vm.volumes {
		infos = append(infos, VolumeInfo{
			VolumeID: id,
			Drive:    v.drive,
			Path:     v.path,
			Size:     v.size(),
		})
	}
	// Sort by ID for deterministic output
	sort.Slice(infos, func(i, j int) bool { return infos[i].VolumeID < infos[j].VolumeID })
	return infos
}

// NumVolumes returns the total number of open volume files.
func (vm *VolumeManager) NumVolumes() int {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	return len(vm.volumes)
}

func (vm *VolumeManager) sync() error {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	for _, v := range vm.volumes {
		if err := v.sync(); err != nil {
			return err
		}
	}
	return nil
}

// Close closes all open volume files.
func (vm *VolumeManager) Close() error {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	var last error
	for _, v := range vm.volumes {
		if err := v.close(); err != nil {
			last = err
		}
	}
	return last
}
