// Package kmutex provides a mutex keyed by string, so operations on one repo
// serialize without blocking operations on other repos.
package kmutex

import "sync"

// KMutex is a set of mutexes keyed by string. The zero value is ready to use.
type KMutex struct {
	mu    sync.Mutex
	locks map[string]*entry
}

type entry struct {
	mu   sync.Mutex
	refs int // goroutines that hold or wait for this key
}

// Lock locks key and returns the function that unlocks it.
func (k *KMutex) Lock(key string) (unlock func()) {
	k.mu.Lock()
	if k.locks == nil {
		k.locks = make(map[string]*entry)
	}
	e, ok := k.locks[key]
	if !ok {
		e = &entry{}
		k.locks[key] = e
	}
	e.refs++
	k.mu.Unlock()

	e.mu.Lock()

	var once sync.Once
	return func() {
		once.Do(func() {
			e.mu.Unlock()
			k.mu.Lock()
			e.refs--
			// Drop entries nobody holds, so the map doesn't grow without bound.
			if e.refs == 0 {
				delete(k.locks, key)
			}
			k.mu.Unlock()
		})
	}
}
