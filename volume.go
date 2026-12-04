package fsys

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// Volume identifies a registered read-only filesystem by its fs:// path or name.
type Volume string

var registry = struct {
	sync.RWMutex
	volumes map[string]fs.FS
	next    uint64
}{volumes: make(map[string]fs.FS)}

func init() {
	registry.volumes[prefix+"OS"] = os.DirFS(string(os.PathSeparator))
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		registry.volumes[prefix+"HOME"] = os.DirFS(home)
	}
}

// AddVolume registers filesystem under the given names and returns the Volume
// for the first name. Each name may include the fs:// prefix. With no names, it
// generates a unique name. Names must contain only ASCII letters, digits,
// underscores or hyphens. It panics without registering any names if a name
// is invalid or already in use, or if filesystem is nil. The filesystem is
// otherwise not checked during registration and should support concurrent reads
// if used concurrently.
func AddVolume(filesystem fs.FS, names ...string) Volume {
	v, err := register(filesystem, names...)
	if err != nil {
		panic(err)
	}
	return v
}

func register(filesystem fs.FS, names ...string) (Volume, error) {
	if filesystem == nil {
		return "", fmt.Errorf("fsys: nil filesystem: %w", fs.ErrInvalid)
	}
	registry.Lock()
	defer registry.Unlock()
	if len(names) == 0 {
		for {
			registry.next++
			path := fmt.Sprintf(prefix+"VOL%d", registry.next)
			if _, exists := registry.volumes[path]; !exists {
				registry.volumes[path] = filesystem
				return Volume(path), nil
			}
		}
	}
	paths := make([]string, len(names))
	seen := make(map[string]bool, len(names))
	for i, input := range names {
		name := strings.TrimPrefix(input, prefix)
		if !validVolumeName(name) {
			return "", fmt.Errorf("fsys: invalid volume name %q: %w", input, fs.ErrInvalid)
		}
		path := prefix + name
		if _, exists := registry.volumes[path]; exists || seen[path] {
			return "", fmt.Errorf("fsys: volume %q: %w", path, fs.ErrExist)
		}
		paths[i] = path
		seen[path] = true
	}
	for _, path := range paths {
		registry.volumes[path] = filesystem
	}
	return Volume(paths[0]), nil
}

func validVolumeName(name string) bool {
	if name == "" {
		return false
	}
	for _, c := range name {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// FS returns the underlying filesystem, or nil if the volume is not registered.
func (v Volume) FS() fs.FS {
	path := v.Path()
	registry.RLock()
	filesystem := registry.volumes[path]
	registry.RUnlock()
	return filesystem
}

func (v Volume) notExist() error {
	return fmt.Errorf("fsys: volume %q: %w", v.Path(), fs.ErrNotExist)
}

// Name returns the volume name without the fs:// prefix.
func (v Volume) Name() string {
	return strings.TrimPrefix(string(v), prefix)
}

// Path returns the fs:// path of the volume, or an empty string for the zero value.
func (v Volume) Path() string {
	path := string(v)
	if path != "" && !strings.HasPrefix(path, prefix) {
		return prefix + path
	}
	return path
}

// String returns the volume path.
func (v Volume) String() string { return v.Path() }

func (v Volume) GoString() string { return v.String() }

// Sub registers a volume rooted at name under the given volume names or a
// generated name. As with fs.Sub, the directory may not be checked immediately.
func (v Volume) Sub(name string, volumeNames ...string) (Volume, error) {
	filesystem := v.FS()
	if filesystem == nil {
		return "", v.notExist()
	}
	sub, err := fs.Sub(filesystem, name)
	if err != nil {
		return "", err
	}
	return register(sub, volumeNames...)
}

// Open opens name in the volume. The caller must close the returned file.
// Names must follow the io/fs path rules.
func (v Volume) Open(name string) (fs.File, error) {
	if filesystem := v.FS(); filesystem != nil {
		return filesystem.Open(name)
	}
	return nil, &fs.PathError{Op: "open", Path: name, Err: v.notExist()}
}

// HTTPFileSystem returns the volume as an [http.FileSystem].
// Opening a file on an unregistered volume returns an error matching [fs.ErrNotExist].
func (v Volume) HTTPFileSystem() http.FileSystem {
	if filesystem := v.FS(); filesystem != nil {
		return http.FS(filesystem)
	}
	return http.FS(v)
}

// FileServer serves the volume with net/http's standard file server.
// If the volume is not registered, the handler returns HTTP 404.
func (v Volume) FileServer() http.Handler {
	if v.FS() == nil {
		return http.NotFoundHandler()
	}
	return http.FileServer(v.HTTPFileSystem())
}

// Exists reports whether name exists. Errors other than not-exist are returned.
func (v Volume) Exists(name string) (bool, error) {
	_, err := v.Stat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// ReadDir returns directory entries sorted by filename.
func (v Volume) ReadDir(name string) ([]fs.DirEntry, error) {
	if filesystem := v.FS(); filesystem != nil {
		return fs.ReadDir(filesystem, name)
	}
	return nil, v.notExist()
}

// Stat returns information about name.
func (v Volume) Stat(name string) (fs.FileInfo, error) {
	if filesystem := v.FS(); filesystem != nil {
		return fs.Stat(filesystem, name)
	}
	return nil, v.notExist()
}

// ReadFile reads a file's complete contents.
func (v Volume) ReadFile(name string) ([]byte, error) {
	if filesystem := v.FS(); filesystem != nil {
		return fs.ReadFile(filesystem, name)
	}
	return nil, v.notExist()
}

// Glob returns names matching pattern relative to the volume root.
func (v Volume) Glob(pattern string) ([]string, error) {
	if filesystem := v.FS(); filesystem != nil {
		return fs.Glob(filesystem, pattern)
	}
	return nil, v.notExist()
}

// ContentHash64 returns the first 64 bits of a SHA-256 hash of file paths and
// contents. Empty directories and metadata are not included. It is intended for
// change detection, not cryptographic verification or persistent identifiers.
func (v Volume) ContentHash64() (uint64, error) {
	filesystem := v.FS()
	if filesystem == nil {
		return 0, v.notExist()
	}
	hash := sha256.New()
	err := fs.WalkDir(filesystem, ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		file, err := filesystem.Open(name)
		if err != nil {
			return err
		}
		fileHash := sha256.New()
		_, copyErr := io.Copy(fileHash, file)
		closeErr := file.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(name)))
		_, _ = hash.Write(size[:])
		_, _ = io.WriteString(hash, name)
		_, _ = hash.Write(fileHash.Sum(nil))
		return nil
	})
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(hash.Sum(nil)), nil
}

// OnUpdate starts an endless polling goroutine that calls fn when file paths or
// contents change. The first successful scan calls fn unless its hash is zero;
// changes before that scan completes may not be detected. It scans the whole
// volume every 100 ms. Scan errors are passed to onError, or ignored when it is
// nil, and polling continues. It panics if fn is nil. Callbacks should return
// promptly; their panics are not recovered. The caller must ensure the filesystem
// supports concurrent reads.
func (v Volume) OnUpdate(fn func(), onError func(error)) {
	if fn == nil {
		panic("fsys: nil update callback")
	}
	go func() {
		for prev := uint64(0); ; time.Sleep(100 * time.Millisecond) {
			if h64, err := v.ContentHash64(); err == nil && h64 != prev {
				prev = h64
				fn()
			} else if err != nil && onError != nil {
				onError(err)
			}
		}
	}()
}
