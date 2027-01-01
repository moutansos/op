package parent

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"
)

const maxCredentialBytes = 8 << 10

// ReadCredential returns the credential stored at path. Errors never include
// the file's contents.
func ReadCredential(path string) (string, error) {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("no credential at %s; run op parent set-credential", path)
	}
	if err != nil {
		return "", fmt.Errorf("read credential: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", fmt.Errorf("read credential: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("credential %s is not a regular file", path)
	}
	// Group read is allowed because Kubernetes mounts secrets that way for
	// non-root users.
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o037 != 0 {
		return "", fmt.Errorf("credential %s can be accessed by other users (mode %04o); run chmod 600 on it", path, info.Mode().Perm())
	}
	if info.Size() > maxCredentialBytes {
		return "", fmt.Errorf("credential %s is too large", path)
	}
	data := make([]byte, info.Size())
	n, err := file.Read(data)
	if err != nil && info.Size() > 0 {
		return "", fmt.Errorf("read credential: %w", err)
	}
	credential, err := cleanCredential(string(data[:n]))
	if err != nil {
		return "", fmt.Errorf("credential %s %w", path, err)
	}
	return credential, nil
}

// WriteCredential atomically replaces the credential at path with a file only
// its owner can read.
func WriteCredential(path, credential string) error {
	credential, err := cleanCredential(credential)
	if err != nil {
		return fmt.Errorf("credential %w", err)
	}
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	// CreateTemp makes the file with mode 0600.
	file, err := os.CreateTemp(directory, ".parent-credential-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.WriteString(credential + "\n")
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func cleanCredential(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("is empty")
	}
	if len(value) > maxCredentialBytes {
		return "", errors.New("is too large")
	}
	if strings.IndexFunc(value, func(r rune) bool { return r > unicode.MaxASCII || unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return "", errors.New("must be a single token without spaces")
	}
	return value, nil
}
