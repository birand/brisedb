package brisedb

import (
	"context"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"math"
	"os"
)

// OpenBlob returns a download stream after checking the full-record checksum
// when present. The caller must close the stream before closing the database.
func (s *Session) OpenBlob(ctx context.Context, addr NeedleAddr) (io.ReadCloser, error) {
	if addr.Size > math.MaxInt64-8 {
		return nil, fmt.Errorf("blob exceeds supported download size")
	}
	return s.db.volumes.openBlob(ctx, addr)
}

func (p *VolumePool) openBlob(ctx context.Context, addr NeedleAddr) (io.ReadCloser, error) {
	p.mu.Lock()
	group := p.registry[addr.VolumeID]
	p.mu.Unlock()
	if group == nil {
		return p.openMemberBlob(ctx, volumeMember{}, addr)
	}

	addr.VolumeID = group.ID
	var lastErr error
	for _, member := range group.Members {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		stream, err := p.openMemberBlob(ctx, member, addr)
		if err == nil {
			return stream, nil
		}
		lastErr = err
	}
	return nil, fmt.Errorf("volume group %d: all members failed (last: %w)", addr.VolumeID, lastErr)
}

func (p *VolumePool) openMemberBlob(ctx context.Context, member volumeMember, addr NeedleAddr) (io.ReadCloser, error) {
	if member.ServerURL == "" {
		section, err := p.local.OpenBlob(addr)
		if err != nil {
			return nil, err
		}
		if addr.Checksum != 0 {
			if err := copyVerifiedBlob(ctx, io.Discard, section, addr); err != nil {
				return nil, err
			}
			if _, err := section.Seek(0, io.SeekStart); err != nil {
				return nil, err
			}
		}
		return io.NopCloser(section), nil
	}

	client := p.remoteByURL(member.ServerURL)
	if client == nil {
		return nil, fmt.Errorf("no client for %q", member.ServerURL)
	}
	body, err := client.OpenRead(ctx, addr.VolumeID, addr.Offset, addr.Size)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return stageRemoteBlob(ctx, body, addr)
}

// Remote data is staged on disk so a failed or corrupt copy can be rejected
// before the HTTP response is committed, using memory independent of blob size.
func stageRemoteBlob(ctx context.Context, body io.Reader, addr NeedleAddr) (_ io.ReadCloser, err error) {
	f, err := os.CreateTemp("", "brisedb-download-*")
	if err != nil {
		return nil, err
	}
	staged := stagedBlob{f}
	defer func() {
		if err != nil {
			staged.Close()
		}
	}()
	if err := copyVerifiedBlob(ctx, f, body, addr); err != nil {
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return staged, nil
}

type stagedBlob struct{ *os.File }

func (b stagedBlob) Close() error {
	return errors.Join(b.File.Close(), os.Remove(b.Name()))
}

func copyVerifiedBlob(ctx context.Context, dst io.Writer, src io.Reader, addr NeedleAddr) error {
	var checksum hash.Hash32
	if addr.Checksum != 0 {
		checksum = crc32.New(blobChecksumTable)
		dst = io.MultiWriter(dst, checksum)
	}
	n, err := io.Copy(dst, io.LimitReader(blobContextReader{ctx, src}, int64(addr.Size)+1))
	if err != nil {
		return err
	}
	if uint64(n) != addr.Size {
		return fmt.Errorf("blob download size = %d, want %d", n, addr.Size)
	}
	if checksum != nil && uint64(checksum.Sum32())+1 != addr.Checksum {
		return fmt.Errorf("volume %d at offset %d: blob checksum mismatch", addr.VolumeID, addr.Offset)
	}
	return nil
}

type blobContextReader struct {
	ctx context.Context
	src io.Reader
}

func (r blobContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(p)
}
