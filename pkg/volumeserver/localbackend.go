package volumeserver

import (
	"fmt"
	"io"
)

// FuncBackend implements Backend using injected functions.
// The cmd/volume-server binary uses this to wire a brisedb.VolumeManager
// into the HTTP server without creating a circular import.
type FuncBackend struct {
	WriteFn         func(data []byte) (WriteResult, error)
	WriteToVolumeFn func(id uint32, data []byte) (WriteResult, error)
	ReadFn          func(volID uint32, offset, size uint64) ([]byte, error)
	ReadRangeFn     func(volID uint32, offset, size, start, length uint64) ([]byte, error)
	OpenBlobFn      func(volID uint32, offset, size uint64) (io.ReadCloser, error)
	SyncVolumeFn    func(id uint32) error
	StatsFn         func() []VolumeStat
}

func (f *FuncBackend) Write(data []byte) (WriteResult, error) { return f.WriteFn(data) }
func (f *FuncBackend) WriteToVolume(id uint32, data []byte) (WriteResult, error) {
	return f.WriteToVolumeFn(id, data)
}
func (f *FuncBackend) Read(volID uint32, offset, size uint64) ([]byte, error) {
	return f.ReadFn(volID, offset, size)
}
func (f *FuncBackend) ReadRange(volID uint32, offset, size, start, length uint64) ([]byte, error) {
	if start > size || length > size-start {
		return nil, fmt.Errorf("blob range exceeds size %d", size)
	}
	if f.ReadRangeFn != nil {
		return f.ReadRangeFn(volID, offset, size, start, length)
	}
	data, err := f.Read(volID, offset, size)
	if err != nil {
		return nil, err
	}
	if uint64(len(data)) != size {
		return nil, fmt.Errorf("blob read size = %d, want %d", len(data), size)
	}
	return data[start : start+length], nil
}
func (f *FuncBackend) SyncVolume(id uint32) error {
	if f.SyncVolumeFn == nil {
		return fmt.Errorf("volume sync not supported")
	}
	return f.SyncVolumeFn(id)
}
func (f *FuncBackend) OpenBlob(volID uint32, offset, size uint64) (io.ReadCloser, error) {
	if f.OpenBlobFn == nil {
		return nil, errBlobStreamUnsupported
	}
	return f.OpenBlobFn(volID, offset, size)
}
func (f *FuncBackend) Stats() []VolumeStat { return f.StatsFn() }
