package brisedb

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/birand/brisedb/internal/dblock"
)

// ReclaimVolume is a volume selected or removed by offline reclamation.
type ReclaimVolume struct {
	VolumeID uint32 `json:"vol_id"`
	Bytes    uint64 `json:"bytes"`
}

type reclaimCandidate struct {
	ReclaimVolume
	path string
}

// ReclaimUnusedVolumes plans or removes fully unreferenced files from the
// default local volume directory of a cleanly shut down database. It does not
// support replicated volume groups or live records on extra drives.
// On an apply failure, the returned list reports files already removed.
func ReclaimUnusedVolumes(dataDir string, apply bool) (result []ReclaimVolume, err error) {
	lock, err := dblock.Acquire(dataDir)
	if err != nil {
		return nil, err
	}
	ownsLock := true
	defer func() {
		if ownsLock {
			err = errors.Join(err, lock.Close())
		}
	}()

	state, err := os.ReadFile(filepath.Join(dataDir, checkpointStateFile))
	if err != nil {
		return nil, fmt.Errorf("read checkpoint before reclaim: %w", err)
	}
	if string(state) != "clean" {
		return nil, fmt.Errorf("volume reclaim requires a cleanly closed database")
	}
	if err := validateReclaimRegistry(dataDir); err != nil {
		return nil, err
	}
	candidates, err := planReclaim(dataDir, time.Now())
	if err != nil {
		return nil, err
	}
	if !apply {
		result := make([]ReclaimVolume, 0, len(candidates))
		for _, candidate := range candidates {
			result = append(result, candidate.ReclaimVolume)
		}
		return result, nil
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	db, err := openLockedDatabase(dataDir, lock)
	if err != nil {
		return nil, err
	}
	ownsLock = false
	defer func() { err = errors.Join(err, db.Close()) }()
	if err := db.Compact(); err != nil {
		return nil, fmt.Errorf("checkpoint before reclaim: %w", err)
	}
	// Verify the checkpoint's actual references, including those that might
	// be expired now. The clock may have changed while planning.
	safe, err := planReclaim(dataDir, time.Unix(0, 0))
	if err != nil {
		return nil, err
	}
	safeIDs := make(map[uint32]struct{}, len(safe))
	for _, candidate := range safe {
		safeIDs[candidate.VolumeID] = struct{}{}
	}
	for _, candidate := range candidates {
		if _, ok := safeIDs[candidate.VolumeID]; !ok {
			continue
		}
		if err := db.volumes.local.removeReclaimedVolume(candidate); err != nil {
			return result, err
		}
		result = append(result, candidate.ReclaimVolume)
		if err := syncDirectory(filepath.Dir(candidate.path)); err != nil {
			return result, fmt.Errorf("sync reclaimed volume directory: %w", err)
		}
	}
	return result, nil
}

func validateReclaimRegistry(dataDir string) error {
	data, err := os.ReadFile(filepath.Join(dataDir, "vol-registry.json"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var registry map[uint32]volumeGroup
	if err := json.Unmarshal(data, &registry); err != nil {
		return fmt.Errorf("read volume registry for reclaim: %w", err)
	}
	for id, group := range registry {
		if len(group.Members) != 1 || group.Members[0].ServerURL != "" {
			return fmt.Errorf("volume %d: reclaim requires a local-only volume registry", id)
		}
	}
	return nil
}

func planReclaim(dataDir string, now time.Time) ([]reclaimCandidate, error) {
	dir := filepath.Join(dataDir, "volumes")
	dirInfo, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !dirInfo.IsDir() {
		return nil, fmt.Errorf("reclaim requires a regular local volumes directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	files := make(map[uint32]reclaimCandidate)
	var greatestID, currentID uint32
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "vol-") || !strings.HasSuffix(name, ".data") {
			continue
		}
		id, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(name, "vol-"), ".data"), 10, 32)
		if err != nil || name != fmt.Sprintf("vol-%06d.data", id) {
			return nil, fmt.Errorf("unrecognized volume filename %q", name)
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("volume file %q is not a regular file", name)
		}
		currentID = uint32(id) // ReadDir sorts names, like VolumeManager startup.
		greatestID = max(greatestID, currentID)
		files[currentID] = reclaimCandidate{
			ReclaimVolume: ReclaimVolume{VolumeID: currentID, Bytes: uint64(info.Size())},
			path:          filepath.Join(dir, name),
		}
	}

	indexPath := filepath.Join(dataDir, "index.hash")
	f, err := os.Open(indexPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	index := &hashIndex{f: f, path: indexPath}
	if err := index.readHeader(); err != nil {
		return nil, err
	}
	if index.bucketCount == 0 || index.bucketCount > uint64(math.MaxInt)/8 ||
		index.dataBase < hiHeaderSize || uint64(index.dataBase-hiHeaderSize) != index.bucketCount*8 ||
		index.dataBase > info.Size() || index.entryCount.Load() < 0 {
		return nil, fmt.Errorf("invalid hash index header for reclaim")
	}
	index.writePos.Store(info.Size())
	if index.entryCount.Load() >= forEachThreshold {
		if err := index.loadBuckets(); err != nil {
			return nil, err
		}
	}
	var missingVolume error
	referenced := make(map[uint32]bool)
	if err := index.ForEach(now, func(_ string, addr NeedleAddr, _ int64) bool {
		file, ok := files[addr.VolumeID]
		if !ok || addr.Offset > file.Bytes || file.Bytes-addr.Offset < 8 || addr.Size > file.Bytes-addr.Offset-8 {
			missingVolume = fmt.Errorf("live record outside the local volume files: volume %d", addr.VolumeID)
			return false
		}
		referenced[addr.VolumeID] = true
		return true
	}); err != nil {
		return nil, err
	}
	if missingVolume != nil {
		return nil, missingVolume
	}
	var candidates []reclaimCandidate
	for id, file := range files {
		if !referenced[id] && id != currentID && id != greatestID && file.Bytes > 0 {
			candidates = append(candidates, file)
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].VolumeID < candidates[j].VolumeID })
	return candidates, nil
}

func (vm *VolumeManager) removeReclaimedVolume(candidate reclaimCandidate) error {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	v := vm.volumes[candidate.VolumeID]
	if v == nil || v.path != candidate.path {
		return fmt.Errorf("volume %d changed during reclaim", candidate.VolumeID)
	}
	opened, err := v.f.Stat()
	if err != nil {
		return err
	}
	current, err := os.Lstat(candidate.path)
	if err != nil {
		return err
	}
	if !os.SameFile(opened, current) || uint64(current.Size()) != candidate.Bytes {
		return fmt.Errorf("volume %d changed during reclaim", candidate.VolumeID)
	}
	// The offline handle has no readers. Close before removing for Windows,
	// and leave the registry's old IDs in place as a high-water mark.
	delete(vm.volumes, candidate.VolumeID)
	if err := v.close(); err != nil {
		return err
	}
	return os.Remove(candidate.path)
}
