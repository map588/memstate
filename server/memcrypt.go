package main

// Encryption of a memory directory (user decisions 2026-12-09 and
// 2026-12-13). One pre-shared key per directory. Each memory file is
// sealed with AES-256-GCM, and its name is an HMAC of the keypath, so the
// files in git show no keypath and no text. The key stays outside the
// repository, in the key store next to the store file, and only
// "memstate repo-key --get" shows it, on a terminal.

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	// memCipherName is the cipher of the marker. A marker with another
	// cipher is refused.
	memCipherName = "aes-256-gcm"
	// memKeyPrefix starts the key text. It gives a version and a shape that
	// a person and a secret scanner can see.
	memKeyPrefix = "msk1_"
	memKeyBytes  = 32
	// memSealMagic starts each encrypted memory file.
	memSealMagic  = "MSE1"
	memKeyIDBytes = 8
	memNonceBytes = 12
	// memSealHeader is the magic, the key id and the nonce.
	memSealHeader = len(memSealMagic) + memKeyIDBytes + memNonceBytes
	memSealExt    = ".enc"
	// memNameHex is the length of the file name of an encrypted memory, in
	// hex characters.
	memNameHex = 32
	// memKeyDirName is the key store below the directory of the store file.
	memKeyDirName = "keys"
)

// memCrypt is the cipher of an encrypted memory directory.
type memCrypt struct {
	id      [memKeyIDBytes]byte
	aead    cipher.AEAD
	nameKey []byte
}

// keyID gives the public name of the key: 16 hex characters.
func (c *memCrypt) keyID() string { return hex.EncodeToString(c.id[:]) }

// newMemKey makes a random key.
func newMemKey() []byte {
	k := make([]byte, memKeyBytes)
	if _, err := rand.Read(k); err != nil {
		panic(err) // crypto/rand.Read does not fail on supported systems
	}
	return k
}

// memKeyText gives the form of a key that a person copies.
func memKeyText(key []byte) string {
	return memKeyPrefix + base64.RawURLEncoding.EncodeToString(key)
}

// parseMemKeyText reads a key text. Spaces and line ends around it are
// ignored. The error never holds the text.
func parseMemKeyText(text string) ([]byte, error) {
	text = strings.TrimSpace(text)
	rest, ok := strings.CutPrefix(text, memKeyPrefix)
	if !ok {
		return nil, fmt.Errorf("a key starts with %s", memKeyPrefix)
	}
	key, err := base64.RawURLEncoding.Strict().DecodeString(rest)
	if err != nil || len(key) != memKeyBytes {
		return nil, fmt.Errorf("a key is %s and %d characters of base64url", memKeyPrefix, base64.RawURLEncoding.EncodedLen(memKeyBytes))
	}
	return key, nil
}

// newMemCrypt makes the cipher of a key. Three subkeys come from the key
// through HKDF-SHA256: the file key, the name key and the key id.
func newMemCrypt(key []byte) (*memCrypt, error) {
	if len(key) != memKeyBytes {
		return nil, fmt.Errorf("a key has %d bytes", memKeyBytes)
	}
	sub := func(info string, n int) ([]byte, error) {
		return hkdf.Key(sha256.New, key, nil, "memstate directory "+info, n)
	}
	fileKey, err := sub("file key", 32)
	if err != nil {
		return nil, err
	}
	nameKey, err := sub("name key", 32)
	if err != nil {
		return nil, err
	}
	id, err := sub("key id", memKeyIDBytes)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(fileKey)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	c := &memCrypt{aead: aead, nameKey: nameKey}
	copy(c.id[:], id)
	return c, nil
}

// fileName gives the name of the encrypted file of a keypath. It hides the
// keypath and is the same for each version, so a change of a memory
// changes one file.
func (c *memCrypt) fileName(keypath string) string {
	mac := hmac.New(sha256.New, c.nameKey)
	mac.Write([]byte(keypath))
	return hex.EncodeToString(mac.Sum(nil))[:memNameHex] + memSealExt
}

// seal encrypts the text of a memory file. rel is the path of the file
// below the memory directory, with "/": it is part of the additional data,
// so a file that someone moves to another name or to another host
// directory does not open.
func (c *memCrypt) seal(rel string, plain []byte) []byte {
	out := make([]byte, memSealHeader, memSealHeader+len(plain)+c.aead.Overhead())
	copy(out, memSealMagic)
	copy(out[len(memSealMagic):], c.id[:])
	if _, err := rand.Read(out[len(memSealMagic)+memKeyIDBytes : memSealHeader]); err != nil {
		panic(err) // crypto/rand.Read does not fail on supported systems
	}
	nonce := out[len(memSealMagic)+memKeyIDBytes : memSealHeader]
	return c.aead.Seal(out, nonce, plain, sealData(out[:memSealHeader], rel))
}

// open decrypts a file that seal made for the path rel.
func (c *memCrypt) open(rel string, data []byte) ([]byte, error) {
	if len(data) < memSealHeader+c.aead.Overhead() || string(data[:len(memSealMagic)]) != memSealMagic {
		return nil, errors.New("not an encrypted memory file")
	}
	id := data[len(memSealMagic) : len(memSealMagic)+memKeyIDBytes]
	if !bytes.Equal(id, c.id[:]) {
		return nil, fmt.Errorf("the file has the key %x, and the directory has the key %s", id, c.keyID())
	}
	nonce := data[len(memSealMagic)+memKeyIDBytes : memSealHeader]
	plain, err := c.aead.Open(nil, nonce, data[memSealHeader:], sealData(data[:memSealHeader], rel))
	if err != nil {
		return nil, errors.New("the file does not open: it was damaged, changed or moved")
	}
	return plain, nil
}

// sealData is the additional data of GCM: the header of the file and its
// path.
func sealData(header []byte, rel string) []byte {
	return append(append(append([]byte{}, header...), 0), rel...)
}

// memKeyDir gives the key store of a store file.
func memKeyDir(dbPath string) string {
	return filepath.Join(filepath.Dir(dbPath), memKeyDirName)
}

// errNoMemKey says that the key store holds no key with the id.
var errNoMemKey = errors.New("this machine has no key")

// loadMemKey reads the key with the id from the key store.
func loadMemKey(dir, id string) (*memCrypt, error) {
	data, err := os.ReadFile(filepath.Join(dir, id+".key"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w %s", errNoMemKey, id)
	}
	if err != nil {
		return nil, err
	}
	key, err := parseMemKeyText(string(data))
	if err != nil {
		return nil, fmt.Errorf("%s: %v", filepath.Join(dir, id+".key"), err)
	}
	c, err := newMemCrypt(key)
	if err != nil {
		return nil, err
	}
	if c.keyID() != id {
		return nil, fmt.Errorf("%s holds the key %s", filepath.Join(dir, id+".key"), c.keyID())
	}
	return c, nil
}

// readMemKeyText gives the key text of the key with the id, after the
// checks of loadMemKey.
func readMemKeyText(dir, id string) (string, error) {
	if _, err := loadMemKey(dir, id); err != nil {
		return "", err
	}
	data, err := os.ReadFile(filepath.Join(dir, id+".key"))
	return strings.TrimSpace(string(data)), err
}

// saveMemKey writes a key to the key store: the directory has mode 0700
// and the file mode 0600. It gives the path of the file.
func saveMemKey(dir string, key []byte) (string, error) {
	c, err := newMemCrypt(key)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, c.keyID()+".key")
	return path, writePrivateFile(path, []byte(memKeyText(key)+"\n"))
}

// writePrivateFile writes data that only the user may read. The temporary
// file of os.CreateTemp has mode 0600, and the rename keeps it.
func writePrivateFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".key-*.tmp")
	if err != nil {
		return err
	}
	// After the rename the temporary name is gone and this does nothing.
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// memKeyConfig is the git config key, in the local config of a clone, that
// records the key id of its memory directory (user decision 2026-12-13:
// one record for each clone, not for each project, so a second clone of a
// project can be plain or have its own key). "memstate repo-key" and the
// first use of a key write it. A memory directory whose marker then names
// no key, or another key, is refused: memstate.json is plain text in git,
// and a person without the key could remove the encryption block and add
// plain files. Git never pushes the local config, and the record stays
// when the memory directory is removed.
const memKeyConfig = "memstate.keyid"

// cloneKeyID gives the key id that the clone at repo records, or "".
func cloneKeyID(repo string) (string, error) {
	out, err := exec.Command("git", "-C", repo, "config", "--local", "--get", memKeyConfig).Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", nil // git config exits 1 for a key that is not set
	}
	if err != nil {
		return "", fmt.Errorf("git config --get %s: %v", memKeyConfig, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// setCloneKeyID records the key id in the clone at repo.
func setCloneKeyID(repo, id string) error {
	return gitConfigLocal(repo, memKeyConfig, id)
}

// forgetCloneKeyID removes the record of the clone at repo.
func forgetCloneKeyID(repo string) error {
	err := exec.Command("git", "-C", repo, "config", "--local", "--unset-all", memKeyConfig).Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 5 {
		return nil // git config exits 5 for a key that is not set
	}
	if err != nil {
		return fmt.Errorf("git config --unset-all %s: %v", memKeyConfig, err)
	}
	return nil
}
