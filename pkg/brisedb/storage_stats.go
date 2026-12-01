package brisedb

import (
	"fmt"
	"math"
	"time"
)

// StorageStats describes local volume files, including eight-byte record headers.
// It excludes the WAL, index, temporary files, and remote volume copies.
type StorageStats struct {
	VolumeBytes      uint64 `json:"volume_bytes"`
	LiveBytes        uint64 `json:"live_bytes"`
	ReclaimableBytes uint64 `json:"reclaimable_bytes"`
}

// StorageStats estimates unused volume space from committed, unexpired records.
// Volume sizes are sampled after the index walk, so concurrent appends that
// are not yet indexed can temporarily appear as reclaimable.
func (db *BriseDB) StorageStats() (StorageStats, error) {
	live, err := db.liveVolumeBytes()
	if err != nil {
		return StorageStats{}, err
	}
	sizes, err := db.volumes.local.volumeFileSizes()
	if err != nil {
		return StorageStats{}, err
	}

	var stats StorageStats
	for id, size := range sizes {
		if size > math.MaxUint64-stats.VolumeBytes || live[id] > size {
			return StorageStats{}, fmt.Errorf("volume %d: inconsistent storage accounting", id)
		}
		stats.VolumeBytes += size
		stats.LiveBytes += live[id]
	}
	stats.ReclaimableBytes = stats.VolumeBytes - stats.LiveBytes
	return stats, nil
}

func (db *BriseDB) liveVolumeBytes() (map[uint32]uint64, error) {
	db.mu.LockAll()
	defer db.mu.UnlockAll()

	live := make(map[uint32]uint64)
	var sizeErr error
	err := db.hindex.ForEach(time.Now(), func(_ string, addr NeedleAddr, _ int64) bool {
		current := live[addr.VolumeID]
		available := math.MaxUint64 - current
		if available < 8 || addr.Size > available-8 {
			sizeErr = fmt.Errorf("volume %d: live byte count overflow", addr.VolumeID)
			return false
		}
		live[addr.VolumeID] = current + 8 + addr.Size
		return true
	})
	if err != nil {
		return nil, err
	}
	return live, sizeErr
}

func (vm *VolumeManager) volumeFileSizes() (map[uint32]uint64, error) {
	vm.mu.Lock()
	volumes := make([]*volume, 0, len(vm.volumes))
	for _, v := range vm.volumes {
		volumes = append(volumes, v)
	}
	vm.mu.Unlock()

	sizes := make(map[uint32]uint64, len(volumes))
	for _, v := range volumes {
		info, err := v.f.Stat()
		if err != nil {
			return nil, fmt.Errorf("stat volume %d: %w", v.id, err)
		}
		sizes[v.id] = uint64(info.Size())
	}
	return sizes, nil
}
