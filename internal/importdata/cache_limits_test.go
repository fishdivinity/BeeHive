package importdata

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func tokenDataWithValueBytes(n int) *ImportData {
	value := strings.Repeat("x", n)
	return &ImportData{
		SourceFormat: SourceGeneric,
		Headers:      []string{"a"},
		Rows: []ParsedRow{{
			RowNumber: 2,
			Cells:     map[string]string{"a": value},
			RawLine:   value,
		}},
		SuggestedMapping: ImportFieldMapping{Tags: []string{}, StripCurrencySymbols: true},
		ParseWarnings:    []ParseWarning{},
	}
}

func probeTokenSize(userID string, data *ImportData) int64 {
	return tokenEntrySize(&TokenEntry{
		UserID:        userID,
		Data:          data,
		Mapping:       data.SuggestedMapping,
		DedupStrategy: DefaultDedupStrategy,
	})
}

func cacheCounts(c *TokenCache) (int, int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.tokens), c.totalBytes
}

type atomicClock struct {
	ns atomic.Int64
}

func newAtomicClock(t time.Time) *atomicClock {
	c := &atomicClock{}
	c.ns.Store(t.UnixNano())
	return c
}

func (c *atomicClock) Now() time.Time { return time.Unix(0, c.ns.Load()).UTC() }

func (c *atomicClock) Advance(d time.Duration) { c.ns.Add(int64(d)) }

func TestTokenCacheRejectsSingleEntryOverBudget(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	data := tokenDataWithValueBytes(8192)
	size := probeTokenSize("u1", data)
	if size <= 0 {
		t.Fatal("entry size must be positive")
	}
	cache := NewTokenCacheWithOptions(TokenCacheOptions{
		Now:             func() time.Time { return now },
		TTL:             TokenTTL,
		MaxBytes:        size * 4,
		MaxUserBytes:    size - 1,
		MaxEntries:      10,
		CleanupInterval: time.Hour,
	})
	defer cache.Close()
	token, expiresAt, err := cache.SaveTokenData("u1", data, data.SuggestedMapping, nil, DefaultDedupStrategy, nil)
	if !errors.Is(err, ErrTokenCacheBudget) {
		t.Fatalf("SaveTokenData err = %v want ErrTokenCacheBudget", err)
	}
	if token != "" || !expiresAt.IsZero() {
		t.Fatalf("rejected save returned token=%q expires=%v", token, expiresAt)
	}
	if count, total := cacheCounts(cache); count != 0 || total != 0 {
		t.Fatalf("rejected save left %d entries / %d bytes", count, total)
	}
	if got := cache.EntryCount(); got != 0 {
		t.Fatalf("EntryCount = %d want 0", got)
	}
}

func TestTokenCacheOversizedEntryDoesNotEvictExisting(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	small := tokenDataWithValueBytes(1024)
	large := tokenDataWithValueBytes(16384)
	smallSize := probeTokenSize("u1", small)
	largeSize := probeTokenSize("u2", large)
	cache := NewTokenCacheWithOptions(TokenCacheOptions{
		Now:             func() time.Time { return now },
		TTL:             TokenTTL,
		MaxBytes:        largeSize * 4,
		MaxUserBytes:    smallSize * 2,
		MaxEntries:      10,
		CleanupInterval: time.Hour,
	})
	defer cache.Close()
	keep, _, err := cache.SaveTokenData("u1", small, small.SuggestedMapping, nil, DefaultDedupStrategy, nil)
	if err != nil {
		t.Fatalf("small save: %v", err)
	}
	if _, _, err := cache.SaveTokenData("u2", large, large.SuggestedMapping, nil, DefaultDedupStrategy, nil); !errors.Is(err, ErrTokenCacheBudget) {
		t.Fatalf("large save err = %v want ErrTokenCacheBudget", err)
	}
	if cache.GetTokenData(keep, "u1") == nil {
		t.Fatal("oversized save must not evict an existing token")
	}
	if count, total := cacheCounts(cache); count != 1 || total != smallSize {
		t.Fatalf("cache after rejected save: entries=%d bytes=%d want 1/%d", count, total, smallSize)
	}
}

func TestTokenCacheGlobalBudgetEvictsOldest(t *testing.T) {
	clock := newAtomicClock(time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC))
	data := tokenDataWithValueBytes(2048)
	size := probeTokenSize("u1", data)
	cache := NewTokenCacheWithOptions(TokenCacheOptions{
		Now:             clock.Now,
		TTL:             TokenTTL,
		MaxBytes:        size*2 + 1,
		MaxUserBytes:    size * 4,
		MaxEntries:      10,
		CleanupInterval: time.Hour,
	})
	defer cache.Close()
	t1, _, err := cache.SaveTokenData("u1", data, data.SuggestedMapping, nil, DefaultDedupStrategy, nil)
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Second)
	t2, _, err := cache.SaveTokenData("u2", data, data.SuggestedMapping, nil, DefaultDedupStrategy, nil)
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Second)
	t3, _, err := cache.SaveTokenData("u3", data, data.SuggestedMapping, nil, DefaultDedupStrategy, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cache.GetTokenData(t1, "u1") != nil {
		t.Fatal("oldest token should be evicted to satisfy the global byte budget")
	}
	if cache.GetTokenData(t2, "u2") == nil || cache.GetTokenData(t3, "u3") == nil {
		t.Fatal("newer tokens should remain")
	}
	if count, total := cacheCounts(cache); count != 2 || total > cache.MaxBytes() {
		t.Fatalf("cache entries=%d bytes=%d limit=%d", count, total, cache.MaxBytes())
	}
}

func TestTokenCacheEntryCountBudgetEvictsOldest(t *testing.T) {
	clock := newAtomicClock(time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC))
	data := tokenDataWithValueBytes(256)
	size := probeTokenSize("u1", data)
	cache := NewTokenCacheWithOptions(TokenCacheOptions{
		Now:             clock.Now,
		TTL:             TokenTTL,
		MaxBytes:        size * 10,
		MaxUserBytes:    size * 2,
		MaxEntries:      2,
		CleanupInterval: time.Hour,
	})
	defer cache.Close()
	t1, _, err := cache.SaveTokenData("u1", data, data.SuggestedMapping, nil, DefaultDedupStrategy, nil)
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Second)
	t2, _, err := cache.SaveTokenData("u2", data, data.SuggestedMapping, nil, DefaultDedupStrategy, nil)
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Second)
	t3, _, err := cache.SaveTokenData("u3", data, data.SuggestedMapping, nil, DefaultDedupStrategy, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cache.GetTokenData(t1, "u1") != nil {
		t.Fatal("oldest token should be evicted to satisfy the entry count budget")
	}
	if cache.GetTokenData(t2, "u2") == nil || cache.GetTokenData(t3, "u3") == nil {
		t.Fatal("newer tokens should remain")
	}
	if count, _ := cacheCounts(cache); count != 2 {
		t.Fatalf("entries = %d want 2", count)
	}
}

func TestTokenCachePerUserReplacementReleasesBytes(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	data := tokenDataWithValueBytes(1024)
	size := probeTokenSize("u1", data)
	cache := NewTokenCacheWithOptions(TokenCacheOptions{
		Now:             func() time.Time { return now },
		TTL:             TokenTTL,
		MaxBytes:        size * 4,
		MaxUserBytes:    size * 2,
		MaxEntries:      10,
		CleanupInterval: time.Hour,
	})
	defer cache.Close()
	first, _, err := cache.SaveTokenData("u1", data, data.SuggestedMapping, nil, DefaultDedupStrategy, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := cache.SaveTokenData("u1", data, data.SuggestedMapping, nil, DefaultDedupStrategy, nil)
	if err != nil {
		t.Fatal(err)
	}
	if first == second || cache.GetTokenData(first, "u1") != nil || cache.GetTokenData(second, "u1") == nil {
		t.Fatal("per-user active token replacement failed")
	}
	if count, total := cacheCounts(cache); count != 1 || total != size {
		t.Fatalf("after replacement entries=%d bytes=%d want 1/%d", count, total, size)
	}
}

func TestTokenCacheBackgroundExpiry(t *testing.T) {
	clock := newAtomicClock(time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC))
	data := tokenDataWithValueBytes(256)
	size := probeTokenSize("u1", data)
	cache := NewTokenCacheWithOptions(TokenCacheOptions{
		Now:             clock.Now,
		TTL:             10 * time.Minute,
		MaxBytes:        size * 4,
		MaxUserBytes:    size * 2,
		MaxEntries:      4,
		CleanupInterval: 2 * time.Millisecond,
	})
	defer cache.Close()
	if _, _, err := cache.SaveTokenData("u1", data, data.SuggestedMapping, nil, DefaultDedupStrategy, nil); err != nil {
		t.Fatal(err)
	}
	clock.Advance(11 * time.Minute)
	// No Get/Save/Purge call: the background cleaner must drop the expired entry.
	deadline := time.Now().Add(2 * time.Second)
	for {
		if count, total := cacheCounts(cache); count == 0 {
			if total != 0 {
				t.Fatalf("expired entry bytes not released: %d", total)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background cleaner did not remove expired token")
		}
		time.Sleep(2 * time.Millisecond)
	}
	cache.Close()
	cache.Close()
}

func TestTokenCacheDirectOperationsRejectExpiredEntries(t *testing.T) {
	clock := newAtomicClock(time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC))
	data := tokenDataWithValueBytes(256)
	size := probeTokenSize("u1", data)
	cache := NewTokenCacheWithOptions(TokenCacheOptions{
		Now:             clock.Now,
		TTL:             10 * time.Minute,
		MaxBytes:        size * 4,
		MaxUserBytes:    size * 2,
		MaxEntries:      4,
		CleanupInterval: time.Hour,
	})
	defer cache.Close()

	t1, _, err := cache.SaveTokenData("u1", data, data.SuggestedMapping, nil, DefaultDedupStrategy, nil)
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(11 * time.Minute)
	if got := cache.UpdateToken(t1, "u1", TokenUpdate{DedupStrategy: new("insert_all")}); got != nil {
		t.Fatal("expired token must not be updated")
	}
	if count, total := cacheCounts(cache); count != 0 || total != 0 {
		t.Fatalf("expired token left after update: entries=%d bytes=%d", count, total)
	}

	t2, _, err := cache.SaveTokenData("u1", data, data.SuggestedMapping, nil, DefaultDedupStrategy, nil)
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(11 * time.Minute)
	if got := cache.ConsumeToken(t2, "u1"); got != nil {
		t.Fatal("expired token must not be consumed")
	}
	if count, _ := cacheCounts(cache); count != 0 {
		t.Fatalf("expired token left after consume: %d", count)
	}

	t3, _, err := cache.SaveTokenData("u1", data, data.SuggestedMapping, nil, DefaultDedupStrategy, nil)
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(11 * time.Minute)
	if cache.CancelToken(t3, "u1") {
		t.Fatal("expired token must not be cancelled as active")
	}
	if count, _ := cacheCounts(cache); count != 0 {
		t.Fatalf("expired token left after cancel: %d", count)
	}
}
