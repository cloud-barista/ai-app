package openbao

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	// The SQLite driver is the one written in Go: the binaries are built
	// with CGO_ENABLED=0.
	"github.com/glebarez/sqlite"
	"github.com/rs/zerolog/log"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Names of the files a KeyStore keeps in its folder.
const (
	keyStoreDBFile      = "openbao.db"
	keyStorePrivateFile = "openbao.key"
	keyStorePublicFile  = "openbao.pub"
)

// keyBits is the size of the RSA key the unseal key and the root token are
// encrypted with.
const keyBits = 4096

// ErrNoKeys means the store holds no unseal key: this AI-App never
// initialized an OpenBao, or the store was lost.
var ErrNoKeys = errors.New("no unseal key is stored")

// KeyStore keeps the unseal key and the root token of the OpenBao AI-App
// initialized, so that AI-App can unseal it again after every restart.
//
// They are a row of a SQLite file, encrypted with an RSA key pair that is
// made on first use and kept beside it: the public key encrypts, the private
// key decrypts. The encryption keeps a copy of the SQLite file
// alone, a backup for one, from opening the OpenBao. It does not protect a copy
// of the whole folder, which holds the private key too.
//
// An OpenBao that comes up without its data is initialized again. What was
// stored for the data before stays as a further row, so that the data can be
// opened when it is put back.
type KeyStore struct {
	db  *gorm.DB
	key *rsa.PrivateKey
}

// currentID is the ID of the row the current unseal key is in. Rows of other
// IDs hold earlier ones.
const currentID = 1

// openBaoInit is a row that holds what one initialization gave, both values
// encrypted.
type openBaoInit struct {
	ID           uint   `gorm:"primaryKey"`
	UnsealKeyEnc string `gorm:"column:unseal_key_enc"`
	RootTokenEnc string `gorm:"column:root_token_enc"`
	SavedAt      time.Time
}

// writeCheck is the one row (ID 1) Check writes.
type writeCheck struct {
	ID        uint `gorm:"primaryKey"`
	CheckedAt time.Time
}

// OpenKeyStore opens the store in dir, making the folder, the SQLite file and
// the RSA key when they are not there.
func OpenKeyStore(dir string) (*KeyStore, error) {
	return openKeyStore(dir, keyBits)
}

func openKeyStore(dir string, bits int) (*KeyStore, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("making the OpenBao state folder: %w", err)
	}
	key, err := loadOrMakeKeys(filepath.Join(dir, keyStorePrivateFile), filepath.Join(dir, keyStorePublicFile), bits)
	if err != nil {
		return nil, err
	}

	path := filepath.Join(dir, keyStoreDBFile)
	// SQLite would make the file readable by everyone the umask allows.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}
	if err := db.AutoMigrate(&openBaoInit{}, &writeCheck{}); err != nil {
		closeDB(db)
		return nil, fmt.Errorf("preparing %s: %w", path, err)
	}
	return &KeyStore{db: db, key: key}, nil
}

// Close closes the SQLite file.
func (s *KeyStore) Close() { closeDB(s.db) }

func closeDB(db *gorm.DB) {
	if sqlDB, err := db.DB(); err == nil {
		_ = sqlDB.Close()
	}
}

// Check writes a row, to find out before an OpenBao is initialized that its
// keys can be saved. An OpenBao gives its unseal key once: one that was
// initialized and whose key was not saved can never be opened.
func (s *KeyStore) Check() error {
	if err := s.db.Save(&writeCheck{ID: 1, CheckedAt: time.Now().UTC()}).Error; err != nil {
		return fmt.Errorf("the OpenBao key store cannot be written: %w", err)
	}
	if _, err := s.encrypt("check"); err != nil {
		return fmt.Errorf("the OpenBao key store cannot encrypt: %w", err)
	}
	return nil
}

// Save keeps the unseal key and the root token as the current ones. Those that
// were current are kept as earlier ones.
func (s *KeyStore) Save(unsealKey, rootToken string) error {
	unsealEnc, err := s.encrypt(unsealKey)
	if err != nil {
		return fmt.Errorf("encrypting the unseal key: %w", err)
	}
	tokenEnc, err := s.encrypt(rootToken)
	if err != nil {
		return fmt.Errorf("encrypting the root token: %w", err)
	}
	row := openBaoInit{UnsealKeyEnc: unsealEnc, RootTokenEnc: tokenEnc, SavedAt: time.Now().UTC()}
	if err := s.db.Transaction(func(tx *gorm.DB) error { return makeCurrent(tx, row) }); err != nil {
		return fmt.Errorf("saving the unseal key: %w", err)
	}
	return nil
}

// Promote makes the keys of the row with id the current ones, and the current
// ones earlier ones.
func (s *KeyStore) Promote(id uint) error {
	if id == currentID {
		return nil
	}
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var row openBaoInit
		if err := tx.First(&row, id).Error; err != nil {
			return err
		}
		if err := tx.Delete(&openBaoInit{}, id).Error; err != nil {
			return err
		}
		return makeCurrent(tx, row)
	})
	if err != nil {
		return fmt.Errorf("making an earlier unseal key the current one: %w", err)
	}
	return nil
}

// makeCurrent writes row as the current one after moving the current one to
// an ID of its own.
func makeCurrent(tx *gorm.DB, row openBaoInit) error {
	var before openBaoInit
	err := tx.First(&before, currentID).Error
	switch {
	case err == nil:
		before.ID = 0
		if err := tx.Create(&before).Error; err != nil {
			return err
		}
	case !errors.Is(err, gorm.ErrRecordNotFound):
		return err
	}
	row.ID = currentID
	return tx.Save(&row).Error
}

// Load returns every pair of unseal key and root token kept, the current one
// first and the earlier ones after it, latest first, or ErrNoKeys. An earlier
// pair that cannot be decrypted is left out.
func (s *KeyStore) Load() ([]KeyPair, error) {
	var rows []openBaoInit
	if err := s.db.Order("id = 1 DESC, saved_at DESC, id DESC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("reading the unseal key: %w", err)
	}
	var pairs []KeyPair
	for _, row := range rows {
		pair, err := s.decryptRow(row)
		if err != nil {
			if row.ID == currentID {
				return nil, err
			}
			log.Warn().Err(err).Uint("id", row.ID).Msg("An earlier unseal key of OpenBao cannot be read")
			continue
		}
		pairs = append(pairs, pair)
	}
	if len(pairs) == 0 {
		return nil, ErrNoKeys
	}
	return pairs, nil
}

func (s *KeyStore) decryptRow(row openBaoInit) (KeyPair, error) {
	unsealKey, err := s.decrypt(row.UnsealKeyEnc)
	if err != nil {
		return KeyPair{}, fmt.Errorf("decrypting the unseal key: %w", err)
	}
	rootToken, err := s.decrypt(row.RootTokenEnc)
	if err != nil {
		return KeyPair{}, fmt.Errorf("decrypting the root token: %w", err)
	}
	return KeyPair{ID: row.ID, UnsealKey: unsealKey, RootToken: rootToken}, nil
}

func (s *KeyStore) encrypt(plain string) (string, error) {
	sealed, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, &s.key.PublicKey, []byte(plain), nil)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(sealed), nil
}

func (s *KeyStore) decrypt(encoded string) (string, error) {
	sealed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	plain, err := rsa.DecryptOAEP(sha256.New(), rand.Reader, s.key, sealed, nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// loadOrMakeKeys reads the RSA key pair, making and writing one when the
// private key is not there: without it nothing the old pair encrypted can be
// read anyway. A public key file that is missing is written again from the
// private key.
func loadOrMakeKeys(privatePath, publicPath string, bits int) (*rsa.PrivateKey, error) {
	if _, err := os.Stat(privatePath); errors.Is(err, os.ErrNotExist) {
		return makeKeys(privatePath, publicPath, bits)
	}
	block, err := readPEM(privatePath)
	if err != nil {
		return nil, err
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", privatePath, err)
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%s does not hold an RSA key", privatePath)
	}

	if _, err := os.Stat(publicPath); errors.Is(err, os.ErrNotExist) {
		return key, writePublicKey(publicPath, key)
	}
	if block, err = readPEM(publicPath); err != nil {
		return nil, err
	}
	parsed, err = x509.ParsePKIXPublicKey(block)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", publicPath, err)
	}
	if public, ok := parsed.(*rsa.PublicKey); !ok || !public.Equal(&key.PublicKey) {
		return nil, fmt.Errorf("%s is not the public key of %s", publicPath, privatePath)
	}
	return key, nil
}

func readPEM(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, fmt.Errorf("%s holds no PEM block", path)
	}
	return block.Bytes, nil
}

func makeKeys(privatePath, publicPath string, bits int) (*rsa.PrivateKey, error) {
	key, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		return nil, fmt.Errorf("making the RSA key pair: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("making the RSA key pair: %w", err)
	}
	if err := writePEM(privatePath, "PRIVATE KEY", der, 0o600); err != nil {
		return nil, err
	}
	return key, writePublicKey(publicPath, key)
}

func writePublicKey(path string, key *rsa.PrivateKey) error {
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return writePEM(path, "PUBLIC KEY", der, 0o644)
}

// writePEM writes under another name and renames, so that a write cut short
// does not leave half a key where the next start reads it. The file and then
// its folder are synced, so that a crash of the host does not either: what the
// key encrypts cannot be read without it.
func writePEM(path, kind string, der []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	err := writeSynced(tmp, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), mode)
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("writing %s: %w", path, err)
	}
	// The file is in place already, and some filesystems do not sync a folder.
	if err := syncDir(filepath.Dir(path)); err != nil {
		log.Warn().Err(err).Str("file", path).Msg("The folder of an OpenBao key file could not be synced to disk")
	}
	return nil
}

func writeSynced(path string, content []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(content)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}
