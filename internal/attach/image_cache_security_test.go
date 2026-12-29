package attach

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func imageCacheStats(c *ImageCache) (entries int, total int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries), c.totalBytes
}

func TestImageCacheByteBudgetLRUAndOversize(t *testing.T) {
	e := newTestEnv(t, 1024)
	ctx := context.Background()
	var clockNanos atomic.Int64
	clockNanos.Store(e.now.UnixNano())
	clock := func() time.Time { return time.Unix(0, clockNanos.Load()).UTC() }
	cache := NewImageCache(e.st, e.root, clock, time.Hour, WithImageCacheMaxBytes(10))
	defer cache.Close()
	owner := e.users["owner"]

	idA := cache.StoreImage(owner, "image/png", []byte("aaaa")) // 4 bytes
	idB := cache.StoreImage(owner, "image/png", []byte("bbbb")) // 4 bytes
	if idA == "" || idB == "" {
		t.Fatal("store returned empty id")
	}
	if entries, total := imageCacheStats(cache); entries != 2 || total != 8 {
		t.Fatalf("after two stores entries=%d total=%d, want 2/8", entries, total)
	}
	// Peek touches A, making B the least recently used entry.
	if _, _, ok := cache.PeekImage(owner, idA); !ok {
		t.Fatal("peek A failed")
	}
	idC := cache.StoreImage(owner, "image/png", []byte("cccc")) // 4 bytes → evict B
	if idC == "" {
		t.Fatal("store C failed")
	}
	if _, _, ok := cache.PeekImage(owner, idA); !ok {
		t.Fatal("recently used A was evicted")
	}
	if _, _, ok := cache.PeekImage(owner, idC); !ok {
		t.Fatal("new entry C missing")
	}
	if _, _, ok := cache.PeekImage(owner, idB); ok {
		t.Fatal("least recently used B was not evicted")
	}
	if entries, total := imageCacheStats(cache); entries != 2 || total != 8 {
		t.Fatalf("after LRU eviction entries=%d total=%d, want 2/8", entries, total)
	}

	// A single image larger than the whole budget is not cached and does not
	// evict existing entries.
	if id := cache.StoreImage(owner, "image/png", []byte("0123456789X")); id != "" {
		t.Fatalf("oversize image stored as %q", id)
	}
	if entries, total := imageCacheStats(cache); entries != 2 || total != 8 {
		t.Fatalf("oversize store changed cache entries=%d total=%d", entries, total)
	}

	if _, _, ok := cache.ConsumeImage(ctx, owner, idA); !ok {
		t.Fatal("consume A failed")
	}
	if entries, total := imageCacheStats(cache); entries != 1 || total != 4 {
		t.Fatalf("after consume entries=%d total=%d, want 1/4", entries, total)
	}
	// TTL expires the remaining entry even without access to Consume.
	clockNanos.Store(e.now.Add(2 * time.Hour).UnixNano())
	if _, _, ok := cache.PeekImage(owner, idC); ok {
		t.Fatal("expired entry still visible")
	}
	if entries, total := imageCacheStats(cache); entries != 0 || total != 0 {
		t.Fatalf("after TTL entries=%d total=%d, want 0/0", entries, total)
	}
}

func TestImageCacheBackgroundSweepExpiresEntries(t *testing.T) {
	e := newTestEnv(t, 1024)
	var clockNanos atomic.Int64
	clockNanos.Store(e.now.UnixNano())
	clock := func() time.Time { return time.Unix(0, clockNanos.Load()).UTC() }
	cache := NewImageCache(e.st, e.root, clock, time.Minute,
		WithImageCacheMaxBytes(1<<20), WithImageCacheSweepInterval(5*time.Millisecond))
	id := cache.StoreImage(e.users["owner"], "image/png", []byte("img"))
	if id == "" {
		t.Fatal("store failed")
	}
	clockNanos.Store(e.now.Add(2 * time.Minute).UnixNano())
	deadline := time.Now().Add(2 * time.Second)
	for {
		entries, total := imageCacheStats(cache)
		if entries == 0 && total == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("background sweep did not evict expired entry: entries=%d total=%d", entries, total)
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Peek must not resurrect an expired entry.
	if _, _, ok := cache.PeekImage(e.users["owner"], id); ok {
		t.Fatal("expired entry visible after background sweep")
	}
	cache.Close()
	cache.Close()
	if got := cache.StoreImage(e.users["owner"], "image/png", []byte("img")); got != "" {
		t.Fatalf("store after Close returned %q", got)
	}
}

func TestImageCacheConcurrentBounded(t *testing.T) {
	e := newTestEnv(t, 1024)
	ctx := context.Background()
	const maxBytes = 64
	cache := NewImageCache(e.st, e.root, func() time.Time { return e.now }, time.Hour, WithImageCacheMaxBytes(maxBytes))
	defer cache.Close()
	owner := e.users["owner"]

	var wg sync.WaitGroup
	var mu sync.Mutex
	ids := make([]string, 0, 400)
	for worker := range 8 {
		wg.Go(func() {
			for i := range 50 {
				payload := []byte(fmt.Sprintf("%08d", worker*50+i)) // 8 bytes
				id := cache.StoreImage(owner, "image/png", payload)
				if id != "" {
					mu.Lock()
					ids = append(ids, id)
					mu.Unlock()
					// Another user's consume must never remove the entry.
					_, _, _ = cache.ConsumeImage(ctx, e.users["editor"], id)
					_, _, _ = cache.PeekImage(owner, id)
				}
				if entries, total := imageCacheStats(cache); total > maxBytes || entries > maxBytes/8 {
					t.Errorf("cache exceeded budget mid-flight: entries=%d total=%d", entries, total)
					return
				}
			}
		})
	}
	wg.Wait()
	if entries, total := imageCacheStats(cache); total > maxBytes || entries > 8 {
		t.Fatalf("cache exceeded budget: entries=%d total=%d", entries, total)
	}
	var consumeWG sync.WaitGroup
	for _, id := range ids {
		consumeWG.Go(func() {
			_, _, _ = cache.ConsumeImage(ctx, owner, id)
			_, _, _ = cache.PeekImage(owner, id)
		})
	}
	consumeWG.Wait()
	// Entries may remain (evicted ones); total must stay within budget.
	if entries, total := imageCacheStats(cache); total > maxBytes || entries > 8 {
		t.Fatalf("cache exceeded budget after consume: entries=%d total=%d", entries, total)
	}
}

func TestImageCacheReserveCommitRelease(t *testing.T) {
	e := newTestEnv(t, 1024)
	ctx := context.Background()
	var clockNanos atomic.Int64
	clockNanos.Store(e.now.UnixNano())
	clock := func() time.Time { return time.Unix(0, clockNanos.Load()).UTC() }
	cache := NewImageCache(e.st, e.root, clock, time.Hour, WithImageCacheMaxBytes(16))
	defer cache.Close()
	owner := e.users["owner"]
	id := cache.StoreImage(owner, "image/png", []byte("12345678"))
	if id == "" {
		t.Fatal("store failed")
	}
	if _, _, _, ok := cache.ReserveImage(e.users["editor"], id); ok {
		t.Fatal("wrong user reserved the image")
	}
	data, mime, lease, ok := cache.ReserveImage(owner, id)
	if !ok || string(data) != "12345678" || mime != "image/png" || lease == "" {
		t.Fatalf("reserve = %q %q %q %v", data, mime, lease, ok)
	}
	// A reservation is exclusive: neither a second reserve nor a consume may
	// take the same image while the lease is outstanding.
	if _, _, _, ok := cache.ReserveImage(owner, id); ok {
		t.Fatal("double reserve succeeded")
	}
	if _, _, ok := cache.ConsumeImage(ctx, owner, id); ok {
		t.Fatal("consume succeeded while reserved")
	}
	if _, _, ok := cache.PeekImage(owner, id); !ok {
		t.Fatal("reserved image not visible to its owner")
	}
	if !cache.ReleaseImage(lease) {
		t.Fatal("release failed")
	}
	if cache.ReleaseImage(lease) {
		t.Fatal("second release succeeded")
	}
	// Release returns the image for a retry with the same bytes.
	data, _, lease, ok = cache.ReserveImage(owner, id)
	if !ok || string(data) != "12345678" {
		t.Fatalf("released image not reservable: %q ok=%v", data, ok)
	}
	if !cache.CommitImage(lease) {
		t.Fatal("commit failed")
	}
	if cache.CommitImage(lease) {
		t.Fatal("second commit succeeded")
	}
	if _, _, _, ok := cache.ReserveImage(owner, id); ok {
		t.Fatal("committed image still reservable")
	}
	if entries, total := imageCacheStats(cache); entries != 0 || total != 0 {
		t.Fatalf("after commit entries=%d total=%d, want 0/0", entries, total)
	}
}

func TestImageCacheReserveConcurrentSingleWinner(t *testing.T) {
	e := newTestEnv(t, 1024)
	cache := NewImageCache(e.st, e.root, func() time.Time { return e.now }, time.Hour)
	defer cache.Close()
	owner := e.users["owner"]
	id := cache.StoreImage(owner, "image/png", []byte("payload"))
	if id == "" {
		t.Fatal("store failed")
	}
	leases := make(chan string, 32)
	var winners atomic.Int32
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			if _, _, lease, ok := cache.ReserveImage(owner, id); ok {
				winners.Add(1)
				leases <- lease
			}
		})
	}
	wg.Wait()
	close(leases)
	if got := winners.Load(); got != 1 {
		t.Fatalf("reserve winners = %d, want 1", got)
	}
	lease := <-leases
	if !cache.ReleaseImage(lease) {
		t.Fatal("release winner failed")
	}
	data, _, secondLease, ok := cache.ReserveImage(owner, id)
	if !ok || string(data) != "payload" || !cache.ReleaseImage(secondLease) {
		t.Fatalf("image lost after concurrent reserve/release: ok=%v data=%q", ok, data)
	}
}

func TestImageCacheReserveBudgetAndLeaseExpiry(t *testing.T) {
	e := newTestEnv(t, 1024)
	var clockNanos atomic.Int64
	clockNanos.Store(e.now.UnixNano())
	clock := func() time.Time { return time.Unix(0, clockNanos.Load()).UTC() }
	cache := NewImageCache(e.st, e.root, clock, time.Hour, WithImageCacheMaxBytes(8))
	defer cache.Close()
	owner := e.users["owner"]
	idA := cache.StoreImage(owner, "image/png", []byte("AAAAAAAA"))
	if idA == "" {
		t.Fatal("store A failed")
	}
	_, _, lease, ok := cache.ReserveImage(owner, idA)
	if !ok {
		t.Fatal("reserve A failed")
	}
	// A reserved entry cannot be evicted to make room for a new image.
	if idB := cache.StoreImage(owner, "image/png", []byte("BBBBBBBB")); idB != "" {
		t.Fatalf("store B evicted a reserved entry: %q", idB)
	}
	if entries, total := imageCacheStats(cache); entries != 1 || total != 8 {
		t.Fatalf("reserved budget entries=%d total=%d, want 1/8", entries, total)
	}
	// Abandoned reservations expire after the normal TTL instead of leaking
	// cache capacity forever.
	clockNanos.Store(e.now.Add(2 * time.Hour).UnixNano())
	if _, _, _, ok := cache.ReserveImage(owner, idA); ok {
		t.Fatal("expired reservation still reservable")
	}
	if entries, total := imageCacheStats(cache); entries != 0 || total != 0 {
		t.Fatalf("after lease expiry entries=%d total=%d, want 0/0", entries, total)
	}
	// Releasing an already expired lease is a no-op.
	if cache.ReleaseImage(lease) || cache.CommitImage(lease) {
		t.Fatal("expired lease still accepted commit/release")
	}
}
