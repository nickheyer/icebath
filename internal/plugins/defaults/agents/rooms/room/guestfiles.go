package room

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Retention, quota, and chunk transfer limits for guest attachment files.
const (
	// guestFileTTL is how long idle guest files are retained.
	guestFileTTL = 24 * time.Hour
	// Per-seat and store-wide storage caps for guest files.
	maxGuestScopeBytes = MaxUploadBytes
	maxGuestScopeFiles = MaxUploads
	maxGuestBytes      = maxStoreFileBytes / 2
	// MaxGuestChunk caps inbound upload chunk size; GuestChunk is the outbound read chunk size.
	MaxGuestChunk = 4 << 20
	GuestChunk    = 1 << 20
)

// guestFileID matches valid guest attachment IDs (`gf_` plus 32 lowercase hex digits).
var guestFileID = lazyRegexp(`^gf_[0-9a-f]{32}$`)

// digestShape matches 64-character lowercase hex SHA-256 digests.
var digestShape = lazyRegexp(`^[0-9a-f]{64}$`)

// GuestFile tracks an inbound or outbound file transferred for a remote guest seat.
type GuestFile struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Mime   string `json:"mime"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	// Received counts bytes received so far; Complete indicates full verification.
	Received int64 `json:"received"`
	Complete bool  `json:"complete"`
}

// Listed converts g into a room File reference.
func (g GuestFile) Listed() File {
	return File{ID: g.ID, Kind: g.Kind, Name: g.Name, Size: g.Size, Mime: g.Mime}
}

// guestFolder returns the directory storing guest attachment files.
func (s *Store) guestFolder() string {
	return filepath.Join(s.Folder(), "guests")
}

// guestPath validates id and returns its disk file path inside guestFolder.
func (s *Store) guestPath(id string) (string, error) {
	if !guestFileID().MatchString(id) {
		return "", refuse(causeNoFile, "File is not available on this icebath instance.")
	}
	folder := s.guestFolder()
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return "", s.unwritten(err)
	}
	return filepath.Join(folder, id), nil
}

const guestFileColumns = "id, name, kind, mime, size, sha256, received, complete"

// scanGuestFile scans one GuestFile row matching guestFileColumns.
func scanGuestFile(row scanner) (GuestFile, error) {
	var file GuestFile
	var complete int
	if err := row.Scan(&file.ID, &file.Name, &file.Kind, &file.Mime, &file.Size, &file.SHA256, &file.Received, &complete); err != nil {
		return GuestFile{}, err
	}
	file.Complete = complete == 1
	return file, nil
}

// declared validates GuestFile metadata, size, media type, and SHA-256 digest format.
func (g GuestFile) declared() error {
	listed := g.Listed()
	listed.ID = "att_00000000000000000000000000000000"
	if err := listed.Check(); err != nil {
		return err
	}
	if !digestShape().MatchString(g.SHA256) {
		return refuse(causeFile, "File %s requires a lowercase hex SHA-256 digest.", g.Name)
	}
	return nil
}

// BeginGuest creates or resumes an inbound guest file transfer for scope, enforcing quotas.
func (s *Store) BeginGuest(ctx context.Context, scope string, file GuestFile) (GuestFile, error) {
	if err := file.declared(); err != nil {
		return GuestFile{}, err
	}
	var held GuestFile
	err := s.write(ctx, func(t *tx) error {
		now := t.stamp()
		existing, err := scanGuestFile(t.QueryRowContext(ctx, `SELECT `+guestFileColumns+` FROM guest_files WHERE scope = ? AND `+
			`direction = 'in' AND sha256 = ?`, scope, file.SHA256))
		switch {
		case err == nil:
			if existing.Size != file.Size {
				return refuse(causeFile, "File %s was previously declared with a different size.", file.Name)
			}
			path, err := s.guestPath(existing.ID)
			if err != nil {
				return err
			}
			// Reconcile disk file size with recorded transfer progress before resuming.
			info, statErr := os.Stat(path)
			switch {
			case statErr != nil || existing.Complete && info.Size() != existing.Size || info.Size() < existing.Received:
				if err := os.WriteFile(path, nil, 0o600); err != nil {
					return s.unwritten(err)
				}
				existing.Received, existing.Complete = 0, false
			case !existing.Complete:
				if err := os.Truncate(path, existing.Received); err != nil {
					return s.unwritten(err)
				}
			}
			if _, err := t.ExecContext(ctx, `UPDATE guest_files SET received = ?, complete = ?, updated_at = ?, expires_at = ? WHERE id = ?`,
				existing.Received, flag(existing.Complete), now, now+guestFileTTL.Milliseconds(), existing.ID); err != nil {
				return err
			}
			held = existing
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		bytes, count, err := t.tally(ctx, `SELECT COALESCE(SUM(size), 0), COUNT(*) FROM guest_files WHERE scope = ? AND direction = 'in'`,
			scope)
		if err != nil {
			return err
		}
		if bytes+file.Size > maxGuestScopeBytes || count >= maxGuestScopeFiles {
			return refuse(causeQuota, "%s exceeds the %s and %d-file per-seat limit.", file.Name,
				strs.Size(float64(maxGuestScopeBytes)), maxGuestScopeFiles)
		}
		all, _, err := t.tally(ctx, `SELECT COALESCE(SUM(size), 0), COUNT(*) FROM guest_files`)
		if err != nil {
			return err
		}
		if all+file.Size > maxGuestBytes {
			return refuse(causeQuota, "%s exceeds the %s total guest file limit.", file.Name,
				strs.Size(float64(maxGuestBytes)))
		}
		id := "gf_" + strs.Random(16)
		path, err := s.guestPath(id)
		if err != nil {
			return err
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			return s.unwritten(err)
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO guest_files (id, scope, direction, name, kind, mime, size, sha256, received, `+
			`complete, created_at, updated_at, expires_at) VALUES (?, ?, 'in', ?, ?, ?, ?, ?, 0, 0, ?, ?, ?)`, id, scope, file.Name, file.Kind,
			file.Mime, file.Size, file.SHA256, now, now, now+guestFileTTL.Milliseconds()); err != nil {
			return err
		}
		held = GuestFile{ID: id, Name: file.Name, Kind: file.Kind, Mime: file.Mime, Size: file.Size, SHA256: file.SHA256}
		return nil
	})
	return held, err
}

// ChunkGuest writes an inbound chunk at offset and verifies full file digest and kind once complete.
func (s *Store) ChunkGuest(ctx context.Context, scope, id string, offset int64, data []byte) (GuestFile, error) {
	if len(data) == 0 || len(data) > MaxGuestChunk {
		return GuestFile{}, refuse(causeFile, "File chunk must be between 1 byte and %s.", strs.Size(MaxGuestChunk))
	}
	path, err := s.guestPath(id)
	if err != nil {
		return GuestFile{}, err
	}
	var held GuestFile
	var refused error
	err = s.write(ctx, func(t *tx) error {
		held, refused = GuestFile{}, nil
		file, err := scanGuestFile(t.QueryRowContext(ctx, `SELECT `+guestFileColumns+` FROM guest_files WHERE id = ? AND scope = ? AND `+
			`direction = 'in'`, id, scope))
		if errors.Is(err, sql.ErrNoRows) {
			return refuse(causeNoFile, "File is not available on this icebath instance.")
		}
		if err != nil {
			return err
		}
		if file.Complete {
			held = file
			return nil
		}
		if offset < 0 || offset > file.Received {
			return refuse(causeChanged, "Expected offset <= %d bytes for %s.", file.Received, file.Name)
		}
		end := offset + int64(len(data))
		if end > file.Size {
			return refuse(causeFile, "Chunk exceeds declared file size for %s.", file.Name)
		}
		out, err := os.OpenFile(path, os.O_WRONLY, 0o600)
		if err != nil {
			return s.unwritten(err)
		}
		if _, err := out.WriteAt(data, offset); err != nil {
			out.Close()
			return s.unwritten(err)
		}
		if err := out.Sync(); err != nil {
			out.Close()
			return s.unwritten(err)
		}
		if err := out.Close(); err != nil {
			return s.unwritten(err)
		}
		file.Received = max(file.Received, end)
		if file.Received == file.Size {
			whole, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(whole)
			kind, _ := classify(file.Name, file.Mime, whole)
			switch {
			case int64(len(whole)) != file.Size || hex.EncodeToString(sum[:]) != file.SHA256:
				refused = refuse(causeDamaged, "%s does not match its declared SHA-256 digest. Resend the file.", file.Name)
			case kind != file.Kind:
				refused = refuse(causeFile, "%s content does not match declared file kind.", file.Name)
			}
			if refused != nil {
				os.Remove(path)
				_, err := t.ExecContext(ctx, `DELETE FROM guest_files WHERE id = ?`, id)
				return err
			}
			file.Complete = true
		}
		now := t.stamp()
		if _, err := t.ExecContext(ctx, `UPDATE guest_files SET received = ?, complete = ?, updated_at = ?, expires_at = ? WHERE id = ?`,
			file.Received, flag(file.Complete), now, now+guestFileTTL.Milliseconds(), id); err != nil {
			return err
		}
		held = file
		return nil
	})
	if err == nil && refused != nil {
		return GuestFile{}, refused
	}
	return held, err
}

// HeldGuest reads and verifies a completed inbound guest file by digest and refreshes its TTL.
func (s *Store) HeldGuest(ctx context.Context, scope, digest string, size int64) (GuestFile, []byte, error) {
	var file GuestFile
	err := s.write(ctx, func(t *tx) error {
		var err error
		file, err = scanGuestFile(t.QueryRowContext(ctx, `SELECT `+guestFileColumns+` FROM guest_files WHERE scope = ? AND direction = 'in' `+
			`AND sha256 = ? AND complete = 1`, scope, digest))
		if errors.Is(err, sql.ErrNoRows) {
			return refuse(causeNoFile, "Required input file was not uploaded before the reply request.")
		}
		if err != nil {
			return err
		}
		now := t.stamp()
		_, err = t.ExecContext(ctx, `UPDATE guest_files SET updated_at = ?, expires_at = ? WHERE id = ?`, now,
			now+guestFileTTL.Milliseconds(), file.ID)
		return err
	})
	if err != nil {
		return GuestFile{}, nil, err
	}
	path, err := s.guestPath(file.ID)
	if err != nil {
		return GuestFile{}, nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return GuestFile{}, nil, refuse(causeDamaged, "Input file %s is missing from disk. Resend the file.", file.Name)
	}
	sum := sha256.Sum256(data)
	if int64(len(data)) != size || file.Size != size || hex.EncodeToString(sum[:]) != digest {
		return GuestFile{}, nil, refuse(causeDamaged, "Input file %s no longer matches the uploaded bytes.", file.Name)
	}
	return file, data, nil
}

// Shared holds a reply output file staged for download by the hosting room.
type Shared struct {
	Name string
	Data []byte
}

// StageGuest writes and indexes output files for a guest reply run idempotently.
func (s *Store) StageGuest(ctx context.Context, scope, run string, shared []Shared) ([]GuestFile, error) {
	var out []GuestFile
	err := s.write(ctx, func(t *tx) error {
		out = nil
		rows, err := t.QueryContext(ctx, `SELECT `+guestFileColumns+` FROM guest_files WHERE scope = ? AND direction = 'out' AND run_id = ? `+
			`ORDER BY ordinal`, scope, run)
		if err != nil {
			return err
		}
		for rows.Next() {
			file, err := scanGuestFile(rows)
			if err != nil {
				rows.Close()
				return err
			}
			out = append(out, file)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if len(out) > 0 {
			return nil
		}
		now := t.stamp()
		for ordinal, one := range shared {
			name := bareName(one.Name)
			kind, mime := classify(name, "", one.Data)
			sum := sha256.Sum256(one.Data)
			file := GuestFile{ID: "gf_" + strs.Random(16), Name: name, Kind: kind, Mime: mime, Size: int64(len(one.Data)),
				SHA256: hex.EncodeToString(sum[:]), Received: int64(len(one.Data)), Complete: true}
			path, err := s.guestPath(file.ID)
			if err != nil {
				return err
			}
			if err := os.WriteFile(path, one.Data, 0o600); err != nil {
				return s.unwritten(err)
			}
			if _, err := t.ExecContext(ctx, `INSERT INTO guest_files (id, scope, direction, run_id, ordinal, name, kind, mime, size, sha256, `+
				`received, complete, created_at, updated_at, expires_at) VALUES (?, ?, 'out', ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)`, file.ID, scope,
				run, ordinal, file.Name, file.Kind, file.Mime, file.Size, file.SHA256, file.Size, now, now,
				now+guestFileTTL.Milliseconds()); err != nil {
				return err
			}
			out = append(out, file)
		}
		return nil
	})
	return out, err
}

// ReadGuest reads a chunk starting at offset from a completed outbound guest file.
func (s *Store) ReadGuest(ctx context.Context, scope, id string, offset int64) (GuestFile, []byte, error) {
	path, err := s.guestPath(id)
	if err != nil {
		return GuestFile{}, nil, err
	}
	var file GuestFile
	err = s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		file, err = scanGuestFile(q.QueryRowContext(ctx, `SELECT `+guestFileColumns+` FROM guest_files WHERE id = ? AND scope = ? AND `+
			`direction = 'out' AND complete = 1`, id, scope))
		if errors.Is(err, sql.ErrNoRows) {
			return refuse(causeNoFile, "File is not available on this icebath instance.")
		}
		return err
	})
	if err != nil {
		return GuestFile{}, nil, err
	}
	if offset < 0 || offset >= file.Size {
		return GuestFile{}, nil, refuse(causeFile, "Offset %d is out of range for %d-byte file %s.", offset, file.Size, file.Name)
	}
	in, err := os.Open(path)
	if err != nil {
		return GuestFile{}, nil, refuse(causeDamaged, "File %s is missing from disk.", file.Name)
	}
	defer in.Close()
	chunk := make([]byte, min(int64(GuestChunk), file.Size-offset))
	if _, err := in.ReadAt(chunk, offset); err != nil && !errors.Is(err, io.EOF) {
		return GuestFile{}, nil, err
	}
	return file, chunk, nil
}

// SweepGuests deletes expired guest file records and orphaned files on disk, returning the expired row count.
func (s *Store) SweepGuests(ctx context.Context) (int, error) {
	var gone []string
	err := s.write(ctx, func(t *tx) error {
		var err error
		gone, err = texts(ctx, t, `SELECT id FROM guest_files WHERE expires_at <= ?`, t.stamp())
		if err != nil {
			return err
		}
		_, err = t.ExecContext(ctx, `DELETE FROM guest_files WHERE expires_at <= ?`, t.stamp())
		return err
	})
	if err != nil {
		return 0, err
	}
	for _, id := range gone {
		if path, err := s.guestPath(id); err == nil {
			os.Remove(path)
		}
	}
	kept := map[string]bool{}
	err = s.read(ctx, func(q sqlitex.Querier) error {
		ids, err := texts(ctx, q, `SELECT id FROM guest_files`)
		for _, id := range ids {
			kept[id] = true
		}
		return err
	})
	if err != nil {
		return len(gone), err
	}
	entries, err := os.ReadDir(s.guestFolder())
	if err != nil {
		return len(gone), nil
	}
	cutoff := time.Now().Add(-time.Hour)
	guestID := guestFileID()
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || kept[entry.Name()] || !guestID.MatchString(entry.Name()) || info.ModTime().After(cutoff) {
			continue
		}
		os.Remove(filepath.Join(s.guestFolder(), entry.Name()))
	}
	return len(gone), nil
}
