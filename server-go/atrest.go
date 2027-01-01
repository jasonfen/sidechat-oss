package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
)

// --- Encryption at rest (4.6.0) ---
// With SIDECHAT_DATA_KEY (or SIDECHAT_DATA_KEY_FILE) set, message text,
// webhook secrets and uploaded files are stored AES-256-GCM encrypted.
// Unset, nothing changes. Usernames, rooms, timestamps, mentions, receipts
// and filenames stay plaintext: queries need them.
// ponytail: the key sits on the same host, so this protects copies of the
// DB, files and backups, not a compromised running server.

var dataAEAD cipher.AEAD // nil: encryption off

const encPrefix = "enc1:"

var fileMagic = []byte("SCENC1\n")

const dataKeyCheckKey = "data_key_check"

func loadDataKey() error {
	k := os.Getenv("SIDECHAT_DATA_KEY")
	if f := os.Getenv("SIDECHAT_DATA_KEY_FILE"); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		k = string(b)
	}
	k = strings.TrimSpace(k)
	if k == "" {
		dataAEAD = nil
		return nil
	}
	raw, err := base64.StdEncoding.DecodeString(k)
	if err != nil || len(raw) != 32 {
		return errors.New("SIDECHAT_DATA_KEY must be 32 bytes in base64; make one with `sidechat gen-key`")
	}
	block, _ := aes.NewCipher(raw)
	dataAEAD, _ = cipher.NewGCM(block)
	return nil
}

func genKeyCmd() {
	b := make([]byte, 32)
	rand.Read(b)
	fmt.Println(base64.StdEncoding.EncodeToString(b))
}

func seal(p []byte) []byte {
	nonce := make([]byte, dataAEAD.NonceSize())
	rand.Read(nonce)
	return dataAEAD.Seal(nonce, nonce, p, nil)
}

func unseal(c []byte) ([]byte, error) {
	if dataAEAD == nil || len(c) < dataAEAD.NonceSize() {
		return nil, errors.New("not decryptable")
	}
	n := dataAEAD.NonceSize()
	return dataAEAD.Open(nil, c[:n], c[n:], nil)
}

// encField is what an encrypted column stores.
func encField(s string) string {
	if dataAEAD == nil {
		return s
	}
	return encPrefix + base64.StdEncoding.EncodeToString(seal([]byte(s)))
}

// openField decrypts a stored value; ok is false for plaintext (or a value
// this key can't open).
func openField(s string) (string, bool) {
	if dataAEAD == nil || !strings.HasPrefix(s, encPrefix) {
		return s, false
	}
	b, err := base64.StdEncoding.DecodeString(s[len(encPrefix):])
	if err != nil {
		return s, false
	}
	p, err := unseal(b)
	if err != nil {
		return s, false
	}
	return string(p), true
}

func decField(s string) string { p, _ := openField(s); return p }

func encFile(b []byte) []byte {
	if dataAEAD == nil {
		return b
	}
	return append(append([]byte{}, fileMagic...), seal(b)...)
}

func decFile(b []byte) ([]byte, error) {
	if !bytes.HasPrefix(b, fileMagic) {
		return b, nil
	}
	return unseal(b[len(fileMagic):])
}

// prepareDataEncryption runs after initSchema. It refuses to start with the
// wrong key, or with no key on a DB that was encrypted. With a key it
// encrypts whatever is still plaintext (resumable: done rows are skipped);
// with SIDECHAT_DATA_DECRYPT=1 too it decrypts everything and runs with
// encryption off, the way back to a pre-4.6.0 build.
// verifyDataKey refuses a missing or wrong key for an encrypted database.
func verifyDataKey() error {
	check := mustRow("SELECT value FROM settings WHERE key = ?", dataKeyCheckKey)
	if dataAEAD == nil && check != nil {
		return errors.New("this database is encrypted: set SIDECHAT_DATA_KEY")
	}
	if dataAEAD != nil && check != nil {
		if _, ok := openField(check.Str("value")); !ok {
			return errors.New("SIDECHAT_DATA_KEY does not match the key this database was encrypted with")
		}
	}
	return nil
}

func prepareDataEncryption() error {
	if err := verifyDataKey(); err != nil {
		return err
	}
	if dataAEAD == nil {
		return nil
	}
	check := mustRow("SELECT value FROM settings WHERE key = ?", dataKeyCheckKey)
	if envStr("SIDECHAT_DATA_DECRYPT", "") == "1" {
		n, err := recodeData(false)
		if err != nil {
			return err
		}
		mustExec("DELETE FROM settings WHERE key = ?", dataKeyCheckKey)
		dataAEAD = nil
		fmt.Printf("[at-rest] decrypted %d values; running with encryption off\n", n)
		return nil
	}
	if check == nil {
		mustExec("INSERT INTO settings (key, value) VALUES (?, ?)", dataKeyCheckKey, encField("sidechat"))
	}
	n, err := recodeData(true)
	if err != nil {
		return err
	}
	if n > 0 {
		fmt.Printf("[at-rest] encrypted %d values\n", n)
	}
	// Rewriting a row leaves its old plaintext in the page's unused space
	// until SQLite reuses it: compact the file. Once per encryption pass,
	// and once for databases 4.6.0/4.6.1 encrypted without it.
	const vacuumed = "migration_markers.atrest_vacuum_v4_6_2"
	if n > 0 || mustRow("SELECT 1 FROM settings WHERE key = ?", vacuumed) == nil {
		if _, err = db.Exec("VACUUM"); err == nil {
			_, err = db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
		}
		if err != nil {
			return err
		}
		mustExec("INSERT OR IGNORE INTO settings (key, value) VALUES (?, '1')", vacuumed)
		fmt.Println("[at-rest] compacted the database")
	}
	return nil
}

// recodeData encrypts (or decrypts) every message, webhook secret and file
// not already in the target form, in batches.
func recodeData(encrypt bool) (int, error) {
	want := func(s string) (string, bool) { // new value, whether to write it
		p, isEnc := openField(s)
		if encrypt {
			return encField(p), !isEnc
		}
		return p, isEnc
	}
	total := 0
	for _, t := range []struct{ table, col string }{{"messages", "content"}, {"clients", "webhook_secret"}} {
		last := int64(math.MinInt64) // ids can be negative (history imported before id 1)
		for {
			rows := mustRows(fmt.Sprintf("SELECT id, %s AS v FROM %s WHERE id > ? AND %s IS NOT NULL ORDER BY id LIMIT 500", t.col, t.table, t.col), last)
			if len(rows) == 0 {
				break
			}
			err := withTx(func(tx *sql.Tx) error {
				for _, r := range rows {
					if v, ok := want(r.Str("v")); ok {
						if _, err := tx.Exec(fmt.Sprintf("UPDATE %s SET %s = ? WHERE id = ?", t.table, t.col), v, r.Get("id")); err != nil {
							return err
						}
						total++
					}
				}
				return nil
			})
			if err != nil {
				return total, err
			}
			last = rows[len(rows)-1].Int("id")
		}
	}
	// Every file in the folder, not just those with a row: leftovers from
	// failed uploads hold user data too.
	entries, _ := os.ReadDir(cfg.FilesDir)
	for _, e := range entries {
		if !e.Type().IsRegular() || strings.HasSuffix(e.Name(), ".tmp") {
			continue
		}
		path := cfg.FilesDir + "/" + e.Name()
		b, err := os.ReadFile(path)
		if err != nil {
			return total, err
		}
		isEnc := bytes.HasPrefix(b, fileMagic)
		if encrypt == isEnc {
			continue
		}
		var out []byte
		if encrypt {
			out = encFile(b)
		} else if out, err = decFile(b); err != nil {
			return total, fmt.Errorf("%s: %w", path, err)
		}
		// Write beside it, then rename: a crash leaves the old file whole.
		if err := os.WriteFile(path+".tmp", out, 0o600); err != nil {
			return total, err
		}
		if err := os.Rename(path+".tmp", path); err != nil {
			return total, err
		}
		total++
	}
	return total, nil
}
