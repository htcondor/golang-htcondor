package httpserver

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/collections/crypt"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/webapi/httpserver/appdb/seal"
)

func testSigningKey(t *testing.T, id string) crypt.KEK {
	t.Helper()
	return crypt.KEK{ID: id, Material: mustRand32(t)}
}

func writeTestKEKFile(t *testing.T) (path string, master []byte) {
	t.Helper()
	master = mustRand32(t)
	path = filepath.Join(t.TempDir(), "kek")
	if err := os.WriteFile(path, master, 0o600); err != nil {
		t.Fatalf("write kek: %v", err)
	}
	return path, master
}

// startSealer is one server start: setupSealer against db with the given
// KEK file and signing keys. It fails the test on error.
func startSealer(t *testing.T, db *sql.DB, kekFile string, keys ...crypt.KEK) *seal.Sealer {
	t.Helper()
	sealer, _, err := setupSealer(context.Background(), db, kekFile, keys, nil)
	if err != nil {
		t.Fatalf("setupSealer(file=%q, keys=%v): %v", kekFile, kekIDs(keys), err)
	}
	return sealer
}

// startSealerErr is a start expected to be refused.
func startSealerErr(t *testing.T, db *sql.DB, kekFile string, keys ...crypt.KEK) error {
	t.Helper()
	sealer, _, err := setupSealer(context.Background(), db, kekFile, keys, nil)
	if err == nil {
		t.Fatalf("setupSealer(file=%q, keys=%v) succeeded (sealer=%v); want a refusal", kekFile, kekIDs(keys), sealer != nil)
	}
	return err
}

const testSealedPEM = "sealed-pem-fixture"

func saveSealedSecret(t *testing.T, db *sql.DB, sealer *seal.Sealer) {
	t.Helper()
	st := NewOAuth2Storage(db)
	st.SetSealer(sealer)
	if err := st.SaveRSAKey(context.Background(), testSealedPEM); err != nil {
		t.Fatalf("SaveRSAKey: %v", err)
	}
	var dek []byte
	if err := db.QueryRowContext(context.Background(), `SELECT private_key_pem_dek FROM oauth2_rsa_keys WHERE id = 1`).Scan(&dek); err != nil {
		t.Fatalf("read dek: %v", err)
	}
	if len(dek) == 0 {
		t.Fatalf("secret was stored unsealed")
	}
}

func assertSecretOpens(t *testing.T, db *sql.DB, sealer *seal.Sealer) {
	t.Helper()
	if sealer == nil {
		t.Fatalf("nil sealer; cannot open the sealed secret")
	}
	st := NewOAuth2Storage(db)
	st.SetSealer(sealer)
	got, err := st.LoadRSAKey(context.Background())
	if err != nil || got != testSealedPEM {
		t.Fatalf("LoadRSAKey = %q, %v; want the sealed fixture", got, err)
	}
}

func countWraps(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM db_kek_wraps`).Scan(&n); err != nil {
		t.Fatalf("count db_kek_wraps: %v", err)
	}
	return n
}

func hasSalt(t *testing.T, db *sql.DB) bool {
	t.Helper()
	salt, err := readKEKSalt(context.Background(), db)
	if err != nil {
		t.Fatalf("readKEKSalt: %v", err)
	}
	return len(salt) > 0
}

// Case 2: no KEK file, signing keys present. A KEK is generated once,
// wrapped under each key, and recovered on the next start.
func TestSealerSigningKeysGenerateAndReopen(t *testing.T) {
	db := newTestDB(t, filepath.Join(t.TempDir(), "app.db"))
	pool := testSigningKey(t, "POOL")
	other := testSigningKey(t, "OTHER")

	s1 := startSealer(t, db, "", pool, other)
	if s1 == nil {
		t.Fatal("no sealer with signing keys available")
	}
	if n := countWraps(t, db); n != 2 {
		t.Fatalf("db_kek_wraps has %d rows, want one per signing key (2)", n)
	}
	if hasSalt(t, db) {
		t.Error("signing-key mode created a kek_metadata salt; that marks a file-sealed database")
	}
	saveSealedSecret(t, db, s1)

	s2 := startSealer(t, db, "", pool, other)
	assertSecretOpens(t, db, s2)
	if n := countWraps(t, db); n != 2 {
		t.Errorf("restart changed db_kek_wraps to %d rows, want 2", n)
	}
}

// Case 2, rotation: a key that appears gets a wrap of its own, after
// which an old key can go away while the new one still opens.
func TestSealerSigningKeyRotation(t *testing.T) {
	db := newTestDB(t, filepath.Join(t.TempDir(), "app.db"))
	oldKey := testSigningKey(t, "OLD")
	newKey := testSigningKey(t, "NEW")

	saveSealedSecret(t, db, startSealer(t, db, "", oldKey))
	if n := countWraps(t, db); n != 1 {
		t.Fatalf("db_kek_wraps has %d rows, want 1", n)
	}

	assertSecretOpens(t, db, startSealer(t, db, "", oldKey, newKey))
	if n := countWraps(t, db); n != 2 {
		t.Fatalf("after adding NEW, db_kek_wraps has %d rows, want 2", n)
	}

	// OLD withdrawn; NEW alone must open it.
	assertSecretOpens(t, db, startSealer(t, db, "", newKey))
	if n := countWraps(t, db); n != 2 {
		t.Errorf("after removing OLD, db_kek_wraps has %d rows, want 2", n)
	}
}

// Rows match keys by material, so a key whose file was renamed still
// opens the database and does not grow a duplicate row.
func TestSealerSigningKeyRenamed(t *testing.T) {
	db := newTestDB(t, filepath.Join(t.TempDir(), "app.db"))
	k := testSigningKey(t, "POOL")
	saveSealedSecret(t, db, startSealer(t, db, "", k))

	renamed := crypt.KEK{ID: "signing-key", Material: k.Material}
	assertSecretOpens(t, db, startSealer(t, db, "", renamed))
	if n := countWraps(t, db); n != 1 {
		t.Errorf("db_kek_wraps has %d rows after a rename, want 1", n)
	}
}

// Case 3: rows exist and no available key opens any of them. Refuse,
// name both sides, and leave the database untouched.
func TestSealerRefusesWhenNoSigningKeyOpens(t *testing.T) {
	db := newTestDB(t, filepath.Join(t.TempDir(), "app.db"))
	stored := testSigningKey(t, "STORED")
	saveSealedSecret(t, db, startSealer(t, db, "", stored))

	// Same name, different material: a regenerated key, not the one
	// the database is wrapped under.
	imposter := testSigningKey(t, "STORED")
	stranger := testSigningKey(t, "STRANGER")
	err := startSealerErr(t, db, "", imposter, stranger)
	msg := err.Error()
	for _, want := range []string{"STORED", "STRANGER", "refusing"} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal %q does not mention %q", msg, want)
		}
	}
	if n := countWraps(t, db); n != 1 {
		t.Errorf("refused start changed db_kek_wraps to %d rows", n)
	}
	if hasSalt(t, db) {
		t.Error("refused start created a kek_metadata salt")
	}

	// No keys at all is the same refusal, not the plaintext fallback.
	_ = startSealerErr(t, db, "")

	// And the right key still opens it afterwards.
	assertSecretOpens(t, db, startSealer(t, db, "", stored))
}

// Case 4: no KEK file and no signing keys is plaintext, as before.
func TestSealerNoKeysNoFileIsPlaintext(t *testing.T) {
	db := newTestDB(t, filepath.Join(t.TempDir(), "app.db"))
	if s := startSealer(t, db, ""); s != nil {
		t.Fatal("got a sealer with neither a KEK file nor a signing key")
	}
	if n := countWraps(t, db); n != 0 {
		t.Errorf("db_kek_wraps has %d rows with no keys", n)
	}
	if hasSalt(t, db) {
		t.Error("plaintext mode created a kek_metadata salt")
	}
}

// Case 1: a KEK file and no signing keys behaves as it always has --
// derived from the file and the salt, and nothing in db_kek_wraps.
func TestSealerFileOnlyUnchanged(t *testing.T) {
	db := newTestDB(t, filepath.Join(t.TempDir(), "app.db"))
	kekPath, master := writeTestKEKFile(t)

	s := startSealer(t, db, kekPath)
	saveSealedSecret(t, db, s)
	if n := countWraps(t, db); n != 0 {
		t.Errorf("file-only start wrote %d db_kek_wraps rows", n)
	}

	// The sealer is the HKDF of the file and the salt, so a sealer
	// built by hand the old way opens what it sealed.
	salt, err := readKEKSalt(context.Background(), db)
	if err != nil || len(salt) == 0 {
		t.Fatalf("no salt after a file start: %v", err)
	}
	dbKey, err := seal.DeriveDBKey(master, salt)
	if err != nil {
		t.Fatal(err)
	}
	byHand, err := seal.New(dbKey)
	if err != nil {
		t.Fatal(err)
	}
	assertSecretOpens(t, db, byHand)
	assertSecretOpens(t, db, startSealer(t, db, kekPath))
}

// Case 5: a file-sealed database, started once with the file and the
// signing keys, opens afterwards with the signing keys alone. What is
// wrapped is the derived DB key, never the operator's master bytes.
func TestSealerFileToSigningKeyMigration(t *testing.T) {
	db := newTestDB(t, filepath.Join(t.TempDir(), "app.db"))
	kekPath, master := writeTestKEKFile(t)
	pool := testSigningKey(t, "POOL")

	// A database sealed by the file before signing keys came into it.
	saveSealedSecret(t, db, startSealer(t, db, kekPath))

	// One start with both: the derived key is wrapped under POOL.
	assertSecretOpens(t, db, startSealer(t, db, kekPath, pool))
	if n := countWraps(t, db); n != 1 {
		t.Fatalf("migration wrote %d db_kek_wraps rows, want 1", n)
	}
	wraps, err := loadDBKEKWraps(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := unwrapDBKEK(wraps, []crypt.KEK{pool})
	if err != nil {
		t.Fatalf("unwrap: %v", err)
	}
	salt, _ := readKEKSalt(context.Background(), db)
	derived, _ := seal.DeriveDBKey(master, salt)
	if !bytes.Equal(got, derived) {
		t.Error("the wrapped key is not the file's derived DB key")
	}
	if bytes.Equal(got, master) {
		t.Error("the operator's master KEK bytes were wrapped")
	}

	// The file is deleted; the signing key alone opens the database.
	if err := os.Remove(kekPath); err != nil {
		t.Fatal(err)
	}
	assertSecretOpens(t, db, startSealer(t, db, "", pool))

	// A signing key added later gets a wrap too.
	assertSecretOpens(t, db, startSealer(t, db, "", pool, testSigningKey(t, "NEXT")))
	if n := countWraps(t, db); n != 2 {
		t.Errorf("db_kek_wraps has %d rows after adding a key, want 2", n)
	}
}

// Case 5, the other side: a file-sealed database that was never
// wrapped under a signing key, started without its file, is refused
// rather than given a fresh KEK -- whether or not keys are present.
func TestSealerFileDBWithoutWrapsRefusesWithoutFile(t *testing.T) {
	db := newTestDB(t, filepath.Join(t.TempDir(), "app.db"))
	kekPath, _ := writeTestKEKFile(t)
	saveSealedSecret(t, db, startSealer(t, db, kekPath))

	err := startSealerErr(t, db, "", testSigningKey(t, "POOL"))
	if !strings.Contains(err.Error(), "HTTP_API_KEK_FILE") {
		t.Errorf("refusal %q does not point at HTTP_API_KEK_FILE", err)
	}
	if n := countWraps(t, db); n != 0 {
		t.Errorf("refused start wrote %d db_kek_wraps rows", n)
	}

	// The configured-but-missing file is refused as it always was.
	missing := filepath.Join(t.TempDir(), "gone")
	_ = startSealerErr(t, db, missing, testSigningKey(t, "POOL"))

	// The file still opens it.
	assertSecretOpens(t, db, startSealer(t, db, kekPath))
}

// A database whose KEK was generated under the signing keys cannot be
// opened from a KEK file configured afterwards: the file would derive
// a second key. Refused, and no salt is left behind.
func TestSealerRefusesFileAddedAfterSigningKeyGeneration(t *testing.T) {
	db := newTestDB(t, filepath.Join(t.TempDir(), "app.db"))
	pool := testSigningKey(t, "POOL")
	saveSealedSecret(t, db, startSealer(t, db, "", pool))

	kekPath, _ := writeTestKEKFile(t)
	_ = startSealerErr(t, db, kekPath, pool)
	_ = startSealerErr(t, db, kekPath)
	if hasSalt(t, db) {
		t.Error("refused start created a kek_metadata salt")
	}
	assertSecretOpens(t, db, startSealer(t, db, "", pool))
}

// A KEK file that disagrees with the key wrapped under the signing keys
// is refused rather than sealing new rows under a second key.
func TestSealerRefusesMismatchedFile(t *testing.T) {
	db := newTestDB(t, filepath.Join(t.TempDir(), "app.db"))
	kekPath, _ := writeTestKEKFile(t)
	pool := testSigningKey(t, "POOL")
	saveSealedSecret(t, db, startSealer(t, db, kekPath, pool))

	swapped, _ := writeTestKEKFile(t)
	err := startSealerErr(t, db, swapped, pool)
	if !strings.Contains(err.Error(), "does not hold the key") {
		t.Errorf("unexpected refusal: %v", err)
	}
}

// Item 6: plaintext rows written before any KEK existed are sealed in
// place on the first start with signing keys, the same backfill a KEK
// file gets.
func TestSealerSigningKeysBackfillPlaintext(t *testing.T) {
	db := newTestDB(t, filepath.Join(t.TempDir(), "app.db"))
	if _, err := db.ExecContext(context.Background(), `INSERT INTO oauth2_rsa_keys (id, private_key_pem) VALUES (1, ?)`, testSealedPEM); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), `INSERT INTO idp_hmac_secrets (id, secret) VALUES (1, ?)`, []byte("hmac-plaintext")); err != nil {
		t.Fatal(err)
	}

	sealer, migrated, err := setupSealer(context.Background(), db, "", []crypt.KEK{testSigningKey(t, "POOL")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if migrated != 2 {
		t.Errorf("backfill sealed %d rows, want 2", migrated)
	}
	var raw, dek []byte
	if err := db.QueryRowContext(context.Background(), `SELECT private_key_pem, private_key_pem_dek FROM oauth2_rsa_keys WHERE id = 1`).Scan(&raw, &dek); err != nil {
		t.Fatal(err)
	}
	if len(dek) == 0 || bytes.Equal(raw, []byte(testSealedPEM)) {
		t.Error("plaintext RSA row was not sealed")
	}
	assertSecretOpens(t, db, sealer)
}

// Two rows that open to different keys are refused rather than one of
// them being picked.
func TestUnwrapDBKEKRejectsDisagreeingRows(t *testing.T) {
	k := testSigningKey(t, "POOL")
	a, err := wrapDBKEK(mustRand32(t), k)
	if err != nil {
		t.Fatal(err)
	}
	b, err := wrapDBKEK(mustRand32(t), k)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := unwrapDBKEK([]dbKEKWrap{a, b}, []crypt.KEK{k}); err == nil {
		t.Fatal("unwrapDBKEK accepted two rows holding different keys")
	}
}

// dbKEKSigningKeys reads SEC_PASSWORD_DIRECTORY and the
// HTTP_API_SIGNING_KEY file, unscrambles both the same way, and does
// not list one key twice.
func TestDBKEKSigningKeysSources(t *testing.T) {
	dir := t.TempDir()
	scramble := unscrambleSigningKey // XOR is its own inverse
	poolMaterial := mustRand32(t)
	if err := os.WriteFile(filepath.Join(dir, "POOL"), scramble(poolMaterial), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.NewEmpty()
	cfg.Set("SEC_PASSWORD_DIRECTORY", dir)

	// HTTP_API_SIGNING_KEY at the same POOL file: one key.
	keys := dbKEKSigningKeys(cfg, filepath.Join(dir, "POOL"), nil)
	if len(keys) != 1 || keys[0].ID != "POOL" || !bytes.Equal(keys[0].Material, poolMaterial) {
		t.Fatalf("keys = %v; want POOL once, unscrambled", kekIDs(keys))
	}

	// A separate file holding a different key: both.
	other := filepath.Join(t.TempDir(), "signing-key")
	otherMaterial := mustRand32(t)
	if err := os.WriteFile(other, scramble(otherMaterial), 0o600); err != nil {
		t.Fatal(err)
	}
	keys = dbKEKSigningKeys(cfg, other, nil)
	if got := describeKeyNames(kekIDs(keys)); got != "POOL, signing-key" {
		t.Fatalf("keys = %s; want POOL, signing-key", got)
	}

	// The file alone, with no directory configured, and a missing file
	// ignored.
	keys = dbKEKSigningKeys(nil, other, nil)
	if len(keys) != 1 || !bytes.Equal(keys[0].Material, otherMaterial) {
		t.Fatalf("file-only keys = %v", kekIDs(keys))
	}
	if keys := dbKEKSigningKeys(nil, filepath.Join(t.TempDir(), "absent"), nil); len(keys) != 0 {
		t.Fatalf("missing file produced keys %v", kekIDs(keys))
	}
}
