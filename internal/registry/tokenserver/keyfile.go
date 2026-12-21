package tokenserver

import (
	"crypto/ed25519"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/registry/token"
)

// KeyFile signs with the Ed25519 seed in a file and follows the file when it
// changes, so that a key rotation needs no restart. A mounted Secret changes
// through a new symlink target, which Stat sees as a new modification time.
type KeyFile struct {
	Path   string
	Issuer string
	// Names maps a service name to whether it is a pull-through cache.
	Names map[string]bool

	mu       sync.Mutex
	modified time.Time
	size     int64
	loaded   Static
}

func (k *KeyFile) Service(name string) (Service, bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	info, err := os.Stat(k.Path)
	if err != nil {
		return Service{}, false, err
	}
	if k.loaded == nil || !info.ModTime().Equal(k.modified) || info.Size() != k.size {
		seed, err := os.ReadFile(k.Path)
		if err != nil {
			return Service{}, false, err
		}
		if len(seed) != ed25519.SeedSize {
			return Service{}, false, fmt.Errorf("the registry token key must be a %d-byte Ed25519 seed", ed25519.SeedSize)
		}
		var services Static
		for service, cache := range k.Names {
			issuer, err := token.NewIssuer(k.Issuer, service, ed25519.NewKeyFromSeed(seed))
			if err != nil {
				return Service{}, false, err
			}
			services = append(services, Service{Issuer: issuer, Cache: cache})
		}
		k.loaded, k.modified, k.size = services, info.ModTime(), info.Size()
	}
	return k.loaded.Service(name)
}
