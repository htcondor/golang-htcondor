package httpserver

import (
	"bytes"
	"context"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/collections/crypt"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/logging"
)

// The DB KEK held under the pool signing keys.
//
// With HTTP_API_KEK_FILE set, the DB-instance KEK is derived from that
// file (see the seal package). Without it, the DB KEK is a random
// 32-byte key generated once per database and stored in db_kek_wraps,
// wrapped once per available HTCondor signing key -- the shape of the
// session cache's envelope (sessioncache/sqlite) and of master_keys.
// Any one signing key recovers it; a signing key with no row yet gets
// one on the next start.
//
// When both are present the file-derived DB KEK (the HKDF output bound
// to this database, never the operator's master bytes) is wrapped the
// same way, so the file can later be removed and the database still
// opens.
//
// Rows are matched to keys by trying each key against each row rather
// than by name: a key's name is its file name, and a file that moves
// (HTTP_API_SIGNING_KEY pointed elsewhere) keeps its material. The name
// is kept for messages.

// dbKEKWrapInfo is the HKDF label deriving a wrapping key from signing
// key material. Distinct from every other label derived from the same
// keys (master_keys, the session cache, share URLs, IDTOKENs).
const dbKEKWrapInfo = "htcondor-api/db-kek-wrap/v1"

const (
	dbKEKBytes         = 32
	dbKEKWrapSaltBytes = 16
)

// dbKEKWrap is one row of db_kek_wraps: the DB KEK wrapped by one
// signing key.
type dbKEKWrap struct {
	KeyID   string
	Salt    []byte
	Nonce   []byte
	Wrapped []byte // AES-256-GCM(HKDF(signing key, salt, dbKEKWrapInfo), DB KEK)
}

// errNoDBKEKKey is no available signing key opening any stored wrap.
var errNoDBKEKKey = errors.New("no available signing key opens the database KEK")

func deriveDBKEKWrapKey(material, salt []byte) ([]byte, error) {
	if len(material) == 0 {
		return nil, errors.New("signing key has no material")
	}
	return hkdf.Key(sha256.New, material, salt, dbKEKWrapInfo, dbKEKBytes)
}

// wrapDBKEK wraps dbKEK under k with a fresh salt.
func wrapDBKEK(dbKEK []byte, k crypt.KEK) (dbKEKWrap, error) {
	salt := make([]byte, dbKEKWrapSaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return dbKEKWrap{}, err
	}
	wk, err := deriveDBKEKWrapKey(k.Material, salt)
	if err != nil {
		return dbKEKWrap{}, fmt.Errorf("signing key %q: %w", k.ID, err)
	}
	defer zero(wk)
	nonce, wrapped, err := crypt.Seal(wk, dbKEK)
	if err != nil {
		return dbKEKWrap{}, err
	}
	return dbKEKWrap{KeyID: k.ID, Salt: salt, Nonce: nonce, Wrapped: wrapped}, nil
}

// unwrapDBKEK recovers the DB KEK from rows with any of keys. opened[i]
// reports whether keys[i] opened at least one row, which is how the
// caller knows which keys still need a row of their own.
//
// Returns errNoDBKEKKey when nothing opens, and an error when two rows
// open to different keys: the table is supposed to hold one key, and
// guessing which is the real one could pick the one nothing is sealed
// under.
func unwrapDBKEK(rows []dbKEKWrap, keys []crypt.KEK) (dbKEK []byte, opened []bool, err error) {
	opened = make([]bool, len(keys))
	for i, k := range keys {
		for _, r := range rows {
			wk, err := deriveDBKEKWrapKey(k.Material, r.Salt)
			if err != nil {
				continue
			}
			got, err := crypt.Open(wk, r.Nonce, r.Wrapped)
			zero(wk)
			if err != nil || len(got) != dbKEKBytes {
				continue
			}
			if dbKEK != nil && !bytes.Equal(dbKEK, got) {
				return nil, nil, fmt.Errorf("db_kek_wraps holds two different keys (one opened by signing key %q); "+
					"refusing to choose between them", k.ID)
			}
			if dbKEK == nil {
				dbKEK = got
			}
			opened[i] = true
		}
	}
	if dbKEK == nil {
		return nil, opened, errNoDBKEKKey
	}
	return dbKEK, opened, nil
}

func loadDBKEKWraps(ctx context.Context, db sqlQuerier) ([]dbKEKWrap, error) {
	rows, err := db.QueryContext(ctx, `SELECT key_id, salt, nonce, wrapped FROM db_kek_wraps ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("reading db_kek_wraps: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []dbKEKWrap
	for rows.Next() {
		var w dbKEKWrap
		if err := rows.Scan(&w.KeyID, &w.Salt, &w.Nonce, &w.Wrapped); err != nil {
			return nil, fmt.Errorf("reading db_kek_wraps: %w", err)
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading db_kek_wraps: %w", err)
	}
	return out, nil
}

// addDBKEKWraps wraps dbKEK under every key that did not open an
// existing row and returns the names it added.
func addDBKEKWraps(ctx context.Context, db sqlQuerier, dbKEK []byte, keys []crypt.KEK, opened []bool) ([]string, error) {
	var added []string
	for i, k := range keys {
		if i < len(opened) && opened[i] {
			continue
		}
		w, err := wrapDBKEK(dbKEK, k)
		if err != nil {
			return added, err
		}
		if _, err := db.ExecContext(ctx,
			`INSERT INTO db_kek_wraps (key_id, salt, nonce, wrapped, created_at) VALUES (?, ?, ?, ?, ?)`,
			w.KeyID, w.Salt, w.Nonce, w.Wrapped, time.Now().UTC()); err != nil {
			return added, fmt.Errorf("saving the database KEK wrapped under %q: %w", k.ID, err)
		}
		added = append(added, k.ID)
	}
	return added, nil
}

// readKEKSalt reports the kek_metadata salt without creating one. A
// salt is the mark of a database that HTTP_API_KEK_FILE has sealed.
func readKEKSalt(ctx context.Context, db sqlQuerier) ([]byte, error) {
	var salt []byte
	err := db.QueryRowContext(ctx, `SELECT salt FROM kek_metadata WHERE id = 1`).Scan(&salt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading kek_metadata: %w", err)
	}
	return salt, nil
}

// dbKEKSigningKeys collects the signing keys the DB KEK is wrapped
// under: every key in SEC_PASSWORD_DIRECTORY, plus the
// HTTP_API_SIGNING_KEY file (which defaults to
// SEC_TOKEN_POOL_SIGNING_KEY_FILE), de-duplicated by material. Both are
// read as root, since pool signing keys are root-owned 0600 and this
// server runs privilege-dropped.
//
// A key that cannot be read is left out with a warning rather than
// failing startup: a database that needs it refuses to open with a
// message naming the keys it is wrapped under, and one that does not
// should not be held hostage to an unrelated unreadable file.
func dbKEKSigningKeys(htc *config.Config, signingKeyPath string, logger *logging.Logger) []crypt.KEK {
	keks, err := signingKEKs(htc)
	if err != nil {
		if logger != nil {
			logger.Warn(logging.DestinationHTTP, "Could not read the pool signing keys for the database KEK",
				"error", err)
		}
		keks = nil
	}
	if path := strings.TrimSpace(signingKeyPath); path != "" {
		raw, err := readSigningKeyAsRoot(path)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			if logger != nil {
				logger.Warn(logging.DestinationHTTP, "Could not read the signing key for the database KEK",
					"path", path, "error", err)
			}
		case len(raw) > 0:
			material := unscrambleSigningKey(raw)
			dup, nameTaken := false, false
			id := filepath.Base(path)
			for _, k := range keks {
				if bytes.Equal(k.Material, material) {
					dup = true
				}
				if k.ID == id {
					nameTaken = true
				}
			}
			if !dup {
				if nameTaken {
					id = path
				}
				keks = append(keks, crypt.KEK{ID: id, Material: material})
			}
		}
	}
	sort.Slice(keks, func(i, j int) bool { return keks[i].ID < keks[j].ID })
	return keks
}

// unscrambleSigningKey reverses HTCondor's on-disk scrambling of a
// signing key (XOR with a repeating 0xdeadbeef), as
// htcondor.LoadSigningKeys does for SEC_PASSWORD_DIRECTORY, so a key
// read from either place has the same material.
func unscrambleSigningKey(scrambled []byte) []byte {
	mask := [4]byte{0xde, 0xad, 0xbe, 0xef}
	out := make([]byte, len(scrambled))
	for i := range scrambled {
		out[i] = scrambled[i] ^ mask[i%len(mask)]
	}
	return out
}

func kekIDs(keys []crypt.KEK) []string {
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k.ID)
	}
	return out
}

func wrapIDs(rows []dbKEKWrap) []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range rows {
		if !seen[r.KeyID] {
			seen[r.KeyID] = true
			out = append(out, r.KeyID)
		}
	}
	sort.Strings(out)
	return out
}

func describeKeyNames(ids []string) string {
	if len(ids) == 0 {
		return "none"
	}
	return strings.Join(ids, ", ")
}
