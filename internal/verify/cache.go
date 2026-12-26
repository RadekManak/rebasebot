package verify

// Limits in bytes of what a verifier remembers. The files a sync vendors can
// come to a gigabyte, so none of it may grow with the repository.
const (
	keepLines    = 64 << 20
	keepListings = 32 << 20
	keepDiffs    = 32 << 20
)

// cache remembers answers that depend on Git objects alone, so they never
// go stale. Callers share what it holds and must not change it. It starts
// over when it is full. A nil cache remembers nothing.
type cache[K comparable, V any] struct {
	limit, used int
	kept        map[K]V
}

func newCache[K comparable, V any](limit int) *cache[K, V] {
	return &cache[K, V]{limit: limit, kept: map[K]V{}}
}

func (c *cache[K, V]) get(k K) (V, bool) {
	if c == nil {
		var none V
		return none, false
	}
	v, ok := c.kept[k]
	return v, ok
}

// put remembers v, which takes about size bytes, for a k it does not hold.
func (c *cache[K, V]) put(k K, v V, size int) {
	size += 256 // the key and its place in the map
	if c == nil || size > c.limit {
		return
	}
	if c.used+size > c.limit {
		clear(c.kept)
		c.used = 0
	}
	c.kept[k] = v
	c.used += size
}
