// Package casstore provides compare-and-swap object persistence shared by the
// GitCode write broker, the GitCode webhook inbox and the release ledger.
// Records are JSON documents stored behind an object-store prefix. Every
// mutation uses a strict conditional-write primitive (If-None-Match / If-Match):
// a backend that cannot honour conditional writes fails closed with
// oss.ErrConditionalUnsupported instead of degrading to last-writer-wins.
package casstore

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"strings"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

const maxUpdateAttempts = 5

// Storage is the strict conditional-write surface required by Store. Both the
// MinIO client and ossfake.Memory implement it; other StorageClient backends
// are rejected by the callers (fail closed).
type Storage interface {
	GetObject(ctx context.Context, key string) ([]byte, error)
	PutObjectIfNoneMatchStrict(ctx context.Context, key string, data []byte) error
	PutObjectIfMatchStrict(ctx context.Context, key string, data []byte, matchETag string) error
}

// Store persists documents under prefix with optimistic concurrency.
type Store struct {
	sc     Storage
	prefix string
}

// New returns a Store writing under prefix.
func New(sc Storage, prefix string) *Store {
	return &Store{sc: sc, prefix: strings.Trim(prefix, "/")}
}

// Key returns the object key for a document name.
func (s *Store) Key(name string) string {
	name = strings.TrimLeft(name, "/")
	if s.prefix == "" {
		return name
	}
	return s.prefix + "/" + name
}

// ETag returns the content MD5 hex used by the object store as the ETag of a
// single-part PUT. It must match the backend ETag for conditional writes.
func ETag(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

// Create writes a new document only when the key does not exist yet. An
// existing key yields oss.ErrPreconditionFailed.
func (s *Store) Create(ctx context.Context, name string, data []byte) error {
	return s.sc.PutObjectIfNoneMatchStrict(ctx, s.Key(name), data)
}

// Load reads a document. A missing key yields os.ErrNotExist (wrapped).
func (s *Store) Load(ctx context.Context, name string) ([]byte, error) {
	return s.sc.GetObject(ctx, s.Key(name))
}

// Save replaces a document only if it is still the version the caller read.
func (s *Store) Save(ctx context.Context, name string, data, current []byte) error {
	return s.sc.PutObjectIfMatchStrict(ctx, s.Key(name), data, ETag(current))
}

// Update performs a read-modify-write with optimistic concurrency, retrying
// lost races a bounded number of times. mutate must not perform external side
// effects: it may be invoked more than once.
func (s *Store) Update(ctx context.Context, name string, mutate func(current []byte) ([]byte, error)) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt < maxUpdateAttempts; attempt++ {
		current, err := s.Load(ctx, name)
		if err != nil {
			return nil, err
		}
		next, err := mutate(current)
		if err != nil {
			return nil, err
		}
		if err := s.Save(ctx, name, next, current); err != nil {
			if err == oss.ErrPreconditionFailed {
				lastErr = err
				continue
			}
			return nil, err
		}
		return next, nil
	}
	return nil, lastErr
}
