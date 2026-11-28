package httpserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"

	"github.com/PelicanPlatform/classad/collections/crypt"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/httpserver/appdb/seal"
)

// setupSealer works out the DB-instance KEK, makes sure it is wrapped
// under every available signing key, and returns a ready-to-use Sealer
// plus a count of plaintext rows it migrated to ciphertext.
//
// Where the DB KEK comes from:
//
//   - kekFile set: derived from the operator's master KEK and the
//     kek_metadata salt, exactly as before. If keys are available the
//     derived key is also wrapped under them, so the file can later be
//     removed. A file that does not match the key already wrapped under
//     the signing keys is refused.
//   - kekFile unset, the database has db_kek_wraps rows: recovered from
//     whichever available key opens one. None opening is refused; a
//     fresh key here would orphan every sealed row.
//   - kekFile unset, no rows, keys available, no kek_metadata salt: a
//     random key is generated and wrapped under each of them.
//   - kekFile unset, no rows, a salt: the database was sealed with a
//     KEK file that is no longer configured. Refused when keys are
//     available (generating would orphan the sealed rows); with no keys
//     at all it is the plaintext case below, as before.
//   - kekFile unset, no keys: encryption is disabled and a nil Sealer is
//     returned. Rows already sealed fail to decrypt when read, and the
//     storage helpers say so.
//
// Idempotent: repeated startups with the same inputs produce the same
// key, and rows that are already sealed are detected by their non-null
// DEK column and left alone.
func setupSealer(ctx context.Context, db *sql.DB, kekFile string, keys []crypt.KEK, logger *logging.Logger) (*seal.Sealer, int, error) {
	// Everything that reads the stored key material and decides from
	// it -- including creating the kek_metadata salt -- is one
	// transaction, so two servers starting together on a fresh database
	// cannot each generate a key. See inKeySetupTx.
	var setup *kekSetup
	err := inKeySetupTx(ctx, db, func(tx *sql.Tx) error {
		var err error
		setup, err = resolveDBKEK(ctx, tx, kekFile, keys)
		return err
	})
	if err != nil {
		return nil, 0, err
	}
	if setup.sealer == nil {
		return nil, 0, nil
	}
	if logger != nil {
		logger.Info(logging.DestinationHTTP, "Application database KEK ready",
			"source", setup.source,
			"signing_keys", describeKeyNames(kekIDs(keys)),
			"wrapped_under", describeKeyNames(setup.wrappedUnder),
			"wraps_added", describeKeyNames(setup.wrapsAdded),
		)
	}

	// Encrypt any plaintext rows, after the key is committed. If a row
	// is already sealed under a DIFFERENT KEK (e.g. operator swapped the
	// file), this will surface a "KEK mismatch?" error from
	// sealer.Open; we don't try to recover — the operator has to either
	// restore the original KEK or wipe the rows.
	migrated, err := backfillSealedColumns(ctx, db, setup.sealer, logger)
	if err != nil {
		return nil, 0, fmt.Errorf("backfill: %w", err)
	}
	return setup.sealer, migrated, nil
}

// kekSetup is what resolveDBKEK settled on. A nil sealer is the
// plaintext case.
type kekSetup struct {
	sealer       *seal.Sealer
	source       string
	wrappedUnder []string
	wrapsAdded   []string
}

// resolveDBKEK is setupSealer's decision, made against q -- the setup
// transaction. It reads db_kek_wraps and kek_metadata, opens or
// generates the DB KEK per the cases above, and writes any new wraps
// (and, on the file path, the salt).
func resolveDBKEK(ctx context.Context, q sqlQuerier, kekFile string, keys []crypt.KEK) (*kekSetup, error) {
	wraps, err := loadDBKEKWraps(ctx, q)
	if err != nil {
		return nil, err
	}
	salt, err := readKEKSalt(ctx, q)
	if err != nil {
		return nil, err
	}

	afterKeyRowsRead("db_kek_wraps")

	// What the signing keys say the DB KEK is, when any of them can.
	var wrapped []byte
	var opened []bool
	if len(wraps) > 0 && len(keys) > 0 {
		wrapped, opened, err = unwrapDBKEK(wraps, keys)
		if err != nil && !errors.Is(err, errNoDBKEKKey) {
			return nil, err
		}
		defer zero(wrapped)
	}

	var dbKey []byte
	var source string
	switch {
	case kekFile != "":
		if len(wraps) > 0 && len(salt) == 0 {
			// The file never sealed this database: its KEK was
			// generated and lives only under the signing keys. Deriving
			// from the file would mint a second key and strand every
			// row sealed under the first.
			return nil, fmt.Errorf("HTTP_API_KEK_FILE is set, but this database's KEK was generated "+
				"under the HTCondor signing keys (%s) and cannot be derived from a file; unset HTTP_API_KEK_FILE",
				describeKeyNames(wrapIDs(wraps)))
		}
		fileKey, err := fileDBKey(ctx, q, kekFile)
		if err != nil {
			return nil, err
		}
		defer zero(fileKey)
		if wrapped != nil && !bytes.Equal(wrapped, fileKey) {
			return nil, fmt.Errorf("HTTP_API_KEK_FILE %s does not hold the key this database is sealed "+
				"under (the signing keys' copy differs); restore the original file, or unset "+
				"HTTP_API_KEK_FILE to open the database with the signing keys", kekFile)
		}
		dbKey, source = fileKey, "file"

	case wrapped != nil:
		dbKey, source = wrapped, "signing_keys"

	case len(wraps) > 0:
		// Never generate here: that is the regenerated-key footgun the
		// seal package documents, one level up.
		hint := "Restore one of the stored keys to SEC_PASSWORD_DIRECTORY or HTTP_API_SIGNING_KEY"
		if len(salt) > 0 {
			hint += ", or set HTTP_API_KEK_FILE to the KEK file this database was first sealed with"
		}
		return nil, fmt.Errorf("the application database's KEK is wrapped under signing key(s) %s, "+
			"but no available signing key (%s) opens it; refusing to start rather than generate a new KEK, "+
			"which would make every sealed row unreadable. %s",
			describeKeyNames(wrapIDs(wraps)), describeKeyNames(kekIDs(keys)), hint)

	case len(keys) == 0:
		return &kekSetup{}, nil

	case len(salt) > 0:
		return nil, fmt.Errorf("this database was sealed with HTTP_API_KEK_FILE, which is no longer set, "+
			"and its KEK has not been wrapped under any signing key; refusing to generate a new KEK, which "+
			"would make every sealed row unreadable. Set HTTP_API_KEK_FILE to the original file for one start "+
			"so the key is wrapped under the available signing keys (%s); after that the file can be removed",
			describeKeyNames(kekIDs(keys)))

	default:
		dbKey = make([]byte, dbKEKBytes)
		if _, err := rand.Read(dbKey); err != nil {
			return nil, fmt.Errorf("generating the database KEK: %w", err)
		}
		defer zero(dbKey)
		source = "signing_keys"
	}

	added, err := addDBKEKWraps(ctx, q, dbKey, keys, opened)
	if err != nil {
		return nil, err
	}

	sealer, err := seal.New(dbKey)
	if err != nil {
		return nil, fmt.Errorf("construct sealer: %w", err)
	}
	return &kekSetup{
		sealer:       sealer,
		source:       source,
		wrappedUnder: wrapIDs(wraps),
		wrapsAdded:   added,
	}, nil
}

// fileDBKey derives the DB-instance KEK from the operator's master KEK
// file and this database's kek_metadata salt, creating the salt on
// first use. The master bytes are wiped once derived; only the derived
// key, which is bound to this database, ever leaves this function.
func fileDBKey(ctx context.Context, db sqlQuerier, kekFile string) ([]byte, error) {
	master, err := seal.LoadMasterKEKFromFile(kekFile)
	if err != nil {
		return nil, fmt.Errorf("load master KEK: %w", err)
	}
	defer zero(master)

	salt, err := loadOrCreateKEKSalt(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("kek_metadata salt: %w", err)
	}

	dbKey, err := seal.DeriveDBKey(master, salt)
	if err != nil {
		return nil, fmt.Errorf("derive DB key: %w", err)
	}
	return dbKey, nil
}

// loadOrCreateKEKSalt reads the per-DB salt from kek_metadata. If
// the row doesn't exist (migration 0002 just created the table on
// first startup with KEK enabled), generate a fresh 32-byte salt and
// persist it. The salt is non-secret on its own — it just binds the
// derived DB key to this specific DB instance.
func loadOrCreateKEKSalt(ctx context.Context, db sqlQuerier) ([]byte, error) {
	var salt []byte
	err := db.QueryRowContext(ctx, `SELECT salt FROM kek_metadata WHERE id = 1`).Scan(&salt)
	if err == nil && len(salt) > 0 {
		return salt, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	// First-use path: generate + persist.
	salt, err = seal.NewSalt()
	if err != nil {
		return nil, err
	}
	_, err = db.ExecContext(ctx, `INSERT OR REPLACE INTO kek_metadata (id, salt) VALUES (1, ?)`, salt)
	if err != nil {
		return nil, fmt.Errorf("persist salt: %w", err)
	}
	return salt, nil
}

// sealableRow is a tuple of (table, data column, dek column). Listed
// here so adding a new sealed column is one line plus a small storage
// edit; the backfill walker doesn't need per-table specialization.
type sealableRow struct {
	table   string
	dataCol string
	dekCol  string
}

var sealableRows = []sealableRow{
	{"oauth2_rsa_keys", "private_key_pem", "private_key_pem_dek"},
	{"oauth2_hmac_secrets", "secret", "secret_dek"},
	{"idp_rsa_keys", "private_key_pem", "private_key_pem_dek"},
	{"idp_hmac_secrets", "secret", "secret_dek"},
}

// backfillSealedColumns walks every (table, col, dek) tuple in
// sealableRows and re-encrypts any row where data IS NOT NULL and
// dek IS NULL. Each row is its own transaction-free UPDATE — these
// tables are at-most-one-row (CHECK id = 1) and only written at
// startup, so concurrency isn't a concern.
//
// Returns the number of rows actually re-encrypted so the caller can
// log how much work the migration did.
func backfillSealedColumns(ctx context.Context, db *sql.DB, sealer *seal.Sealer, logger *logging.Logger) (int, error) {
	migrated := 0
	for _, r := range sealableRows {
		// Use a parameterless query — table/col names are constants
		// from sealableRows, so concatenating them into the SQL is
		// safe (no user input).
		//nolint:gosec // identifiers are compile-time constants
		query := fmt.Sprintf(
			`SELECT id, %s FROM %s WHERE %s IS NOT NULL AND (%s IS NULL OR length(%s) = 0)`,
			r.dataCol, r.table, r.dataCol, r.dekCol, r.dekCol,
		)
		rows, err := db.QueryContext(ctx, query)
		if err != nil {
			return migrated, fmt.Errorf("scan %s: %w", r.table, err)
		}
		// Collect into memory; the tables are tiny (one row each).
		type pending struct {
			id   int
			data []byte
		}
		var todo []pending
		for rows.Next() {
			var p pending
			if err := rows.Scan(&p.id, &p.data); err != nil {
				_ = rows.Close()
				return migrated, fmt.Errorf("scan %s row: %w", r.table, err)
			}
			todo = append(todo, p)
		}
		if err := rows.Close(); err != nil {
			return migrated, err
		}
		if err := rows.Err(); err != nil {
			return migrated, err
		}

		for _, p := range todo {
			data, dek, err := sealer.Seal(p.data)
			if err != nil {
				return migrated, fmt.Errorf("seal %s id=%d: %w", r.table, p.id, err)
			}
			//nolint:gosec // identifiers are compile-time constants
			updateQ := fmt.Sprintf(
				`UPDATE %s SET %s = ?, %s = ? WHERE id = ?`,
				r.table, r.dataCol, r.dekCol,
			)
			if _, err := db.ExecContext(ctx, updateQ, data, dek, p.id); err != nil {
				return migrated, fmt.Errorf("update %s id=%d: %w", r.table, p.id, err)
			}
			migrated++
			if logger != nil {
				logger.Info(logging.DestinationHTTP,
					"Encrypted plaintext secret row",
					"table", r.table, "id", p.id,
				)
			}
		}
	}
	return migrated, nil
}

// zero overwrites b with random noise then zeros, then re-randomizes
// once more. Reduces the chance that a long-lived process retains the
// master KEK in resident memory after we're done deriving from it.
// Best-effort: the Go runtime doesn't guarantee no copies were made
// (the slice may have been moved by the GC), but the symbolic intent
// is clear and this is the standard idiom in the stdlib.
func zero(b []byte) {
	if len(b) == 0 {
		return
	}
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = 0
	}
}
