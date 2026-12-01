package brisedb

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const (
	privateDirMode  = 0700
	privateFileMode = 0600
)

const checkpointStateFile = "wal.checkpoint"

func (db *BriseDB) openCheckpoint(dir string) error {
	state, err := os.ReadFile(filepath.Join(dir, checkpointStateFile))
	legacy := os.IsNotExist(err)
	if err != nil && !legacy {
		return fmt.Errorf("read checkpoint state: %w", err)
	}
	if !legacy && string(state) != "clean" && string(state) != "dirty" {
		return fmt.Errorf("invalid WAL checkpoint state %q", state)
	}

	indexPath := filepath.Join(dir, "index.hash")
	if string(state) == "dirty" {
		// The persisted index may include only part of a transaction.
		return db.recoverIndex(indexPath)
	}

	db.hindex, err = openHashIndex(indexPath, 0)
	if err != nil {
		return fmt.Errorf("open hash index: %w", err)
	}
	if db.hindex.entryCount.Load() == 0 {
		info, err := db.walFile.Stat()
		if err != nil {
			return err
		}
		if info.Size() > 0 {
			db.hindex.f.Close()
			db.hindex = nil
			if err := db.recoverIndex(indexPath); err != nil {
				return err
			}
		}
	} else {
		if err := db.rebuildExpiry(); err != nil {
			return fmt.Errorf("rebuild expiry cache: %w", err)
		}
		if legacy {
			// Older releases did not log every index change (e.g. PERSIST).
			// Capture their current index before making the WAL authoritative.
			if err := db.checkpointLegacyWAL(); err != nil {
				return err
			}
		}
	}
	return writeCheckpointState(dir, "dirty")
}

func (db *BriseDB) recoverIndex(path string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".index-recover-*")
	if err != nil {
		return err
	}
	tmp.Close()
	defer os.Remove(tmp.Name())
	index, err := openHashIndex(tmp.Name(), 0)
	if err != nil {
		return err
	}
	defer func() {
		if db.hindex != index {
			index.f.Close()
		}
	}()
	db.hindex = index
	if err := db.replayWAL(); err != nil {
		db.hindex = nil
		return fmt.Errorf("recover hash index from WAL: %w", err)
	}
	if err := index.sync(); err != nil {
		db.hindex = nil
		return fmt.Errorf("sync recovered hash index: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		db.hindex = nil
		return fmt.Errorf("install recovered hash index: %w", err)
	}
	index.path = path
	return nil
}

func (db *BriseDB) checkpointLegacyWAL() error {
	f, err := db.writeCheckpointWAL(time.Now())
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := os.Rename(f.Name(), db.walPath); err != nil {
		f.Close()
		return fmt.Errorf("install legacy WAL checkpoint: %w", err)
	}
	db.walFile.Close()
	db.walFile = f
	// The checkpoint state update syncs this same directory before writes begin.
	return nil
}

func writeCheckpointState(dir, state string) error {
	f, err := os.CreateTemp(dir, ".wal-checkpoint-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(state); err != nil {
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
	if err := os.Rename(f.Name(), filepath.Join(dir, checkpointStateFile)); err != nil {
		return err
	}
	return syncDirectory(dir)
}

func syncDirectory(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// makeDurableDir links newly created directories to their parents before
// storage can acknowledge writes inside them.
func makeDurableDir(path string) error {
	if path == "" {
		return fmt.Errorf("empty directory path")
	}
	path = filepath.Clean(path)
	info, err := os.Stat(path)
	if err == nil {
		if !info.IsDir() {
			return fmt.Errorf("%s is not a directory", path)
		}
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	parent := filepath.Dir(path)
	if err := makeDurableDir(parent); err != nil {
		return err
	}
	if err := os.Mkdir(path, privateDirMode); err != nil && !os.IsExist(err) {
		return err
	}
	return syncDirectory(parent)
}
