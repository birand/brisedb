package brisedb

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/birand/brisedb/pkg/volumeserver"
)

var blobChecksumTable = crc32.MakeTable(crc32.Castagnoli)

// volumeGroup describes one logical write target and its replicas.
//
// When replication is enabled, all members receive every blob written to the
// group in the same order.  Because each member's volume starts empty at
// group-creation time and receives identical appends, offsets are identical
// across primary and all replicas — so a NeedleAddr read against any member
// returns the correct data.
//
// Members[0] is the primary.  Its ServerURL is the empty string when the
// primary is local.  Replicas are Members[1:].
type volumeGroup struct {
	ID      uint32         `json:"id"`
	Members []volumeMember `json:"members"` // [0] = primary
}

// volumeMember identifies one physical copy of a volume group.
// All members use the same ID for their local volume file so that
// WriteToVolume(groupID, data) always appends to the right file.
type volumeMember struct {
	ServerURL string `json:"server_url,omitempty"` // empty = local VolumeManager
}

// VolumePool distributes blob storage across a local VolumeManager and zero
// or more remote HTTP volume servers, with optional replication.
//
// # Volume groups
//
// A group is a set of N backends (1 primary + N-1 replicas) that all hold
// an identical copy of the data.  Every blob written to the group lands in
// vol-{groupID}.data on each member at the same offset.
//
// On write the pool selects a group that still has room (or creates one),
// calls WriteToVolume(groupID, data) on every member, and returns
// NeedleAddr{VolumeID: groupID, Offset: primary.Offset, Size: size}.
//
// On read the pool tries members in order and returns the first success,
// providing automatic failover when a member is down.
type VolumePool struct {
	mu                sync.Mutex
	replicatedWriteMu sync.Mutex // orders appends across all copies of a group
	local             *VolumeManager
	remotes           []*volumeserver.Client
	registry          map[uint32]*volumeGroup
	nextID            uint32
	activeGroup       *volumeGroup // current write target (nil = none yet)
	replicationFactor int          // total copies per group (1 = no replication)
	registryPath      string
	cache             *lruCache // nil = disabled
	syncWrites        bool      // persist new payloads before returning their addresses
}

// newVolumePool creates a VolumePool.
// replicationFactor controls how many copies each blob gets (default 1).
// cacheBytes sets the in-memory LRU read cache size (0 = disabled).
// Existing local volumes are registered for backward compatibility.
func newVolumePool(local *VolumeManager, remotes []*volumeserver.Client, dataDir string, replicationFactor int, cacheBytes uint64) (*VolumePool, error) {
	if replicationFactor < 1 {
		replicationFactor = 1
	}
	p := &VolumePool{
		local:             local,
		remotes:           remotes,
		registry:          make(map[uint32]*volumeGroup),
		replicationFactor: replicationFactor,
		registryPath:      filepath.Join(dataDir, "vol-registry.json"),
		cache:             newLRUCache(cacheBytes),
	}

	if err := p.loadRegistry(); err != nil {
		return nil, err
	}

	// Register existing local volumes as single-member groups for compat.
	for _, info := range local.Stats() {
		id := info.VolumeID
		if _, ok := p.registry[id]; !ok {
			p.registry[id] = &volumeGroup{
				ID:      id,
				Members: []volumeMember{{}}, // empty ServerURL = local
			}
			if id >= p.nextID {
				p.nextID = id + 1
			}
		}
	}

	return p, nil
}

// Write appends data to the active volume group, replicating to all members.
// Returns a NeedleAddr whose Offset is the primary member's offset (identical
// on all members due to group-based writes).
func (p *VolumePool) Write(data []byte) (NeedleAddr, error) {
	if err := p.local.quota.Check(8 + uint64(len(data))); err != nil {
		return NeedleAddr{}, err
	}
	if p.hasRemoteReplicas() {
		p.replicatedWriteMu.Lock()
		defer p.replicatedWriteMu.Unlock()
	}
	p.mu.Lock()
	group, err := p.getOrCreateGroup()
	p.mu.Unlock()
	if err != nil {
		return NeedleAddr{}, err
	}

	// Write to primary first to get the canonical offset.
	primaryAddr, err := p.writeToMember(group.Members[0], group.ID, data)
	if err != nil {
		if len(group.Members) > 1 && !errors.Is(err, ErrStorageQuota) {
			p.sealGroup(group)
		}
		return NeedleAddr{}, fmt.Errorf("volume group %d primary write: %w", group.ID, err)
	}

	// Replicate to remaining members concurrently.
	if len(group.Members) > 1 {
		errCh := make(chan error, len(group.Members)-1)
		for i := 1; i < len(group.Members); i++ {
			i := i
			go func() {
				addr, err := p.writeToMember(group.Members[i], group.ID, data)
				if err == nil && addr != primaryAddr {
					err = fmt.Errorf("address %+v differs from primary %+v", addr, primaryAddr)
				}
				if err != nil {
					err = fmt.Errorf("volume group %d replica %d write: %w", group.ID, i, err)
				}
				errCh <- err
			}()
		}
		var writeErr error
		for range group.Members[1:] {
			if err := <-errCh; err != nil && writeErr == nil {
				writeErr = err
			}
		}
		if writeErr != nil {
			p.sealGroup(group)
			return NeedleAddr{}, writeErr
		}
	}

	primaryAddr.Checksum = uint64(crc32.Checksum(data, blobChecksumTable)) + 1
	return primaryAddr, nil
}

// WriteStream streams size bytes from r into the active volume group without
// buffering the payload in RAM. When replication is enabled (>1 member), it
// falls back to buffering via io.ReadAll so the data can be sent to all members.
func (p *VolumePool) WriteStream(r io.Reader, size int64) (NeedleAddr, error) {
	if size < 0 || size > maxStreamPayloadSize {
		return NeedleAddr{}, fmt.Errorf("invalid stream size %d", size)
	}
	if err := p.local.quota.Check(8 + uint64(size)); err != nil {
		return NeedleAddr{}, err
	}
	if !p.hasRemoteReplicas() {
		p.mu.Lock()
		_, err := p.getOrCreateGroup()
		p.mu.Unlock()
		if err != nil {
			return NeedleAddr{}, err
		}
		checksum := crc32.New(blobChecksumTable)
		addr, err := p.local.WriteStream(io.TeeReader(r, checksum), size)
		addr, err = p.finishLocalWrite(addr, err)
		if err != nil {
			return NeedleAddr{}, err
		}
		addr.Checksum = uint64(checksum.Sum32()) + 1
		return addr, nil
	}

	// Replication: buffer once, then fan out (same as Write).
	data, err := io.ReadAll(io.LimitReader(r, size+1))
	if err != nil {
		return NeedleAddr{}, fmt.Errorf("stream read for replication: %w", err)
	}
	if int64(len(data)) != size {
		return NeedleAddr{}, fmt.Errorf("stream read for replication: expected %d bytes, read %d", size, len(data))
	}
	return p.Write(data)
}

func (p *VolumePool) hasRemoteReplicas() bool {
	return p.replicationFactor > 1 && len(p.remotes) > 0
}

// Read retrieves a blob, checking the LRU cache first.
// On a cache miss it tries group members in order (automatic failover)
// and populates the cache on success.
func (p *VolumePool) Read(addr NeedleAddr) ([]byte, error) {
	return p.readRange(addr, 0, addr.Size)
}

func (p *VolumePool) readRange(addr NeedleAddr, start, length uint64) ([]byte, error) {
	return p.readData(addr, start, length, p.cache)
}

func (p *VolumePool) readData(addr NeedleAddr, start, length uint64, cache *lruCache) ([]byte, error) {
	full := start == 0 && length == addr.Size
	// Cache lookup — no lock needed, lruCache is internally synchronized.
	if cache != nil {
		if data, ok := cache.get(addr); ok {
			return data[start : start+length], nil
		}
	}

	p.mu.Lock()
	group := p.registry[addr.VolumeID]
	p.mu.Unlock()

	read := func(m volumeMember) ([]byte, error) {
		data, err := p.readFromMember(m, addr, start, length, full)
		if err == nil && full && addr.Checksum != 0 && uint64(crc32.Checksum(data, blobChecksumTable))+1 != addr.Checksum {
			return nil, fmt.Errorf("volume %d at offset %d: blob checksum mismatch", addr.VolumeID, addr.Offset)
		}
		return data, err
	}
	var (
		data    []byte
		lastErr error
	)

	if group == nil {
		// Legacy data: assume single local member.
		data, lastErr = read(volumeMember{})
	} else {
		addr.VolumeID = group.ID
		for _, m := range group.Members {
			data, lastErr = read(m)
			if lastErr == nil {
				break
			}
		}
		if lastErr != nil {
			return nil, fmt.Errorf("volume group %d: all members failed (last: %w)", addr.VolumeID, lastErr)
		}
	}

	if lastErr != nil {
		return nil, lastErr
	}

	// Populate cache for future reads.
	if full && cache != nil {
		cache.set(addr, data)
	}
	return data, nil
}

// CacheStats returns LRU cache metrics. Returns zero-value stats if the
// cache is disabled.
func (p *VolumePool) CacheStats() LRUStats {
	if p.cache == nil {
		return LRUStats{}
	}
	return p.cache.Stats()
}

// EnsureVolume opens a local volume by ID (used during WAL replay).
func (p *VolumePool) EnsureVolume(id uint32) error {
	p.mu.Lock()
	if _, ok := p.registry[id]; !ok {
		p.registry[id] = &volumeGroup{
			ID:      id,
			Members: []volumeMember{{}},
		}
		if id >= p.nextID {
			p.nextID = id + 1
		}
	}
	p.mu.Unlock()
	return p.local.EnsureVolume(id)
}

// Stats returns combined stats from local and all remote servers.
func (p *VolumePool) Stats() []VolumeInfo {
	infos := p.local.Stats()
	seen := make(map[string]bool)
	for _, c := range p.remotes {
		if seen[c.BaseURL()] {
			continue
		}
		seen[c.BaseURL()] = true
		stats, err := c.Stats()
		if err != nil {
			continue
		}
		for _, s := range stats {
			infos = append(infos, VolumeInfo{
				VolumeID: s.VolumeID,
				Drive:    s.Drive,
				Path:     s.Path,
				Size:     s.Size,
			})
		}
	}
	return infos
}

// Close closes the local VolumeManager.
func (p *VolumePool) Close() error {
	if err := p.saveRegistry(); err != nil {
		_ = p.local.Close()
		return err
	}
	return p.local.Close()
}

// ------------------------------------------------------------------ //
// Internal helpers
// ------------------------------------------------------------------ //

// getOrCreateGroup returns the active group, creating a new one if needed.
// Caller must hold p.mu.
func (p *VolumePool) getOrCreateGroup() (*volumeGroup, error) {
	// Reuse active group if its primary volume still has room.
	if p.activeGroup != nil {
		primary := p.activeGroup.Members[0]
		if primary.ServerURL == "" {
			// Local primary: reuse until the volume hits the size limit.
			p.local.mu.Lock()
			v := p.local.volumes[p.activeGroup.ID]
			maxSize := p.local.maxVolumeSize
			p.local.mu.Unlock()
			if v != nil && v.size() < maxSize {
				return p.activeGroup, nil
			}
		} else {
			return p.activeGroup, nil
		}
	}

	// Create a new group.
	groupID := p.nextID
	p.nextID++

	backends := p.allBackends() // local first, then remotes
	n := p.replicationFactor
	if n > len(backends) {
		n = len(backends)
	}

	members := make([]volumeMember, n)
	for i := 0; i < n; i++ {
		members[i] = backends[i%len(backends)]
	}

	group := &volumeGroup{ID: groupID, Members: members}
	p.registry[groupID] = group

	if err := p.saveRegistryLocked(); err != nil {
		delete(p.registry, groupID)
		return nil, err
	}
	p.activeGroup = group
	return group, nil
}

// sealGroup keeps existing addresses readable and prevents future appends to
// a group whose members may have advanced by different amounts.
func (p *VolumePool) sealGroup(group *volumeGroup) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.activeGroup == group {
		p.activeGroup = nil
	}
}

// allBackends returns all backends (local first, then remotes) as volumeMembers.
func (p *VolumePool) allBackends() []volumeMember {
	out := make([]volumeMember, 0, 1+len(p.remotes))
	out = append(out, volumeMember{}) // local
	for _, c := range p.remotes {
		out = append(out, volumeMember{ServerURL: c.BaseURL()})
	}
	return out
}

func (p *VolumePool) writeToMember(m volumeMember, groupID uint32, data []byte) (NeedleAddr, error) {
	if m.ServerURL == "" {
		addr, err := p.local.WriteToVolume(groupID, data)
		return p.finishLocalWrite(addr, err)
	}
	client := p.remoteByURL(m.ServerURL)
	if client == nil {
		return NeedleAddr{}, fmt.Errorf("no client for %q", m.ServerURL)
	}
	var res volumeserver.WriteResult
	var err error
	if p.syncWrites {
		res, err = client.WriteToVolumeSync(groupID, data)
	} else {
		res, err = client.WriteToVolume(groupID, data)
	}
	if err != nil {
		return NeedleAddr{}, err
	}
	return NeedleAddr{VolumeID: res.VolumeID, Offset: res.Offset, Size: res.Size}, nil
}

func (p *VolumePool) finishLocalWrite(addr NeedleAddr, err error) (NeedleAddr, error) {
	if err != nil {
		return NeedleAddr{}, err
	}
	if p.syncWrites {
		if err := p.local.SyncVolume(addr.VolumeID); err != nil {
			return NeedleAddr{}, err
		}
	}
	return addr, nil
}

func (p *VolumePool) readFromMember(m volumeMember, addr NeedleAddr, start, length uint64, full bool) ([]byte, error) {
	if m.ServerURL == "" {
		if full {
			return p.local.Read(addr)
		}
		return p.local.ReadRange(addr, start, length)
	}
	client := p.remoteByURL(m.ServerURL)
	if client == nil {
		return nil, fmt.Errorf("no client for %q", m.ServerURL)
	}
	if full {
		return client.Read(addr.VolumeID, addr.Offset, addr.Size)
	}
	return client.ReadRange(addr.VolumeID, addr.Offset, addr.Size, start, length)
}

func (p *VolumePool) remoteByURL(url string) *volumeserver.Client {
	for _, c := range p.remotes {
		if c.BaseURL() == url {
			return c
		}
	}
	return nil
}

func (p *VolumePool) loadRegistry() error {
	f, err := os.Open(p.registryPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open vol-registry: %w", err)
	}
	defer f.Close()

	var reg map[uint32]*volumeGroup
	if err := json.NewDecoder(f).Decode(&reg); err != nil {
		// Registry might be old format (Phase 4); silently start fresh.
		return nil
	}
	for id, g := range reg {
		g.ID = id
		p.registry[id] = g
		if id >= p.nextID {
			p.nextID = id + 1
		}
	}
	return nil
}

// saveRegistry persists the current registry to disk.
// Must NOT be called with p.mu held; use saveRegistryLocked when holding the lock.
func (p *VolumePool) saveRegistry() error {
	p.mu.Lock()
	snap := make(map[uint32]*volumeGroup, len(p.registry))
	for k, v := range p.registry {
		snap[k] = v
	}
	p.mu.Unlock()
	return p.writeRegistrySnap(snap)
}

// saveRegistryLocked persists the registry snapshot already held under p.mu.
// Caller must hold p.mu when calling.
func (p *VolumePool) saveRegistryLocked() error {
	snap := make(map[uint32]*volumeGroup, len(p.registry))
	for k, v := range p.registry {
		snap[k] = v
	}
	return p.writeRegistrySnap(snap)
}

func (p *VolumePool) writeRegistrySnap(snap map[uint32]*volumeGroup) error {
	f, err := os.CreateTemp(filepath.Dir(p.registryPath), ".vol-registry-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := json.NewEncoder(f).Encode(snap); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, p.registryPath); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(p.registryPath))
}
