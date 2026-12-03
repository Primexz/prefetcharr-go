package app

import "time"

type seasonKey struct {
	SeriesID int32
	Season   int32
}

type dedupe[K comparable] struct {
	ttl  time.Duration
	seen map[K]time.Time
}

func newDedupe[K comparable](ttl time.Duration) *dedupe[K] {
	return &dedupe[K]{
		ttl:  ttl,
		seen: make(map[K]time.Time),
	}
}

func (d *dedupe[K]) Seen(key K, now time.Time) bool {
	for k, t := range d.seen {
		if now.Sub(t) > d.ttl {
			delete(d.seen, k)
		}
	}
	if t, ok := d.seen[key]; ok && now.Sub(t) <= d.ttl {
		return true
	}
	return false
}

func (d *dedupe[K]) Mark(key K, now time.Time) {
	d.seen[key] = now
}
