package registry

import "sync"

// keyedLocks serializes whole operations per key. Unlike the parts' own
// locks it is held across calls into any of them, so take it first.
type keyedLocks struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// lock waits for key's lock and returns its unlock.
func (k *keyedLocks) lock(key string) func() {
	k.mu.Lock()
	l := k.locks[key]
	if l == nil {
		if k.locks == nil {
			k.locks = map[string]*sync.Mutex{}
		}
		l = &sync.Mutex{}
		k.locks[key] = l
	}
	k.mu.Unlock()
	l.Lock()
	return l.Unlock
}
