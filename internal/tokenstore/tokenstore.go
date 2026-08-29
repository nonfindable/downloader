// Package tokenstore maps short random tokens to arbitrary callback state.
//
// Telegram inline-button callback_data is capped at 64 bytes, far too small for
// a source URL or a list of search results. Instead we keep that state server
// side under a short token and put only the token in callback_data. Entries
// expire after a TTL and the store is bounded with FIFO eviction so it can't
// grow without limit.
package tokenstore

import (
	"crypto/rand"
	"encoding/base64"
	"sync"
	"time"
)

type entry struct {
	val any
	exp time.Time
}

// Store is a concurrency-safe token -> value map with TTL + capacity bounds.
type Store struct {
	mu    sync.Mutex
	max   int
	ttl   time.Duration
	items map[string]entry
	order []string // insertion order, for eviction once over capacity
}

// New returns a store holding at most max entries, each valid for ttl.
func New(max int, ttl time.Duration) *Store {
	if max <= 0 {
		max = 10000
	}
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	return &Store{max: max, ttl: ttl, items: make(map[string]entry)}
}

// Put stores val under a fresh random token and returns the token.
func (s *Store) Put(val any) string {
	tok := newToken()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.items[tok]; !exists {
		s.order = append(s.order, tok)
		for len(s.order) > s.max {
			oldest := s.order[0]
			s.order = s.order[1:]
			delete(s.items, oldest)
		}
	}
	s.items[tok] = entry{val: val, exp: time.Now().Add(s.ttl)}
	return tok
}

// Get returns the stored value if the token exists and hasn't expired.
func (s *Store) Get(tok string) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.items[tok]
	if !ok {
		return nil, false
	}
	if time.Now().After(e.exp) {
		delete(s.items, tok)
		return nil, false
	}
	return e.val, true
}

// newToken is 9 random bytes as URL-safe base64 (12 chars, alphabet
// [A-Za-z0-9-_]). It never contains '|', which callers use as a delimiter.
func newToken() string {
	var b [9]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}
