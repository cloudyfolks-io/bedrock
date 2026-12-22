package testenv

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/flowcontrol"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// Options describe a control plane. Tests that ask for the same options use the same one, one after another.
type Options struct {
	CRDPaths         []string
	DisableAdmission []string
}

func (o Options) key() string {
	return strings.Join(o.CRDPaths, "\n") + "\n\n" + strings.Join(o.DisableAdmission, ",")
}

// A parallel suite runs at most this many tests with a control plane at a time.
const maxControlPlanes = 3

type pool struct {
	mu       sync.Mutex
	freed    *sync.Cond
	running  bool
	live     int
	idle     []*plane
	stopping sync.WaitGroup
}

var planes = newPool()

func newPool() *pool {
	p := &pool{}
	p.freed = sync.NewCond(&p.mu)
	return p
}

// Main is the TestMain of a package that calls Start.
func Main(m *testing.M) { os.Exit(Run(m)) }

// Run runs the tests of a package, stops the control planes and returns the exit code. It is for a TestMain that does more.
func Run(m *testing.M) int {
	planes.open()
	defer planes.close()
	return m.Run()
}

// Start gives the test an API server that holds nothing from other tests. Starting one takes seconds, so
// the tests of a package share it: when a test ends, its connections are cut and everything it changed is undone.
func Start(t testing.TB, options Options) *rest.Config {
	t.Helper()
	p, err := planes.acquire(options)
	if err != nil {
		t.Fatal(err)
	}
	config, access := p.lease()
	t.Cleanup(func() {
		err := access.close()
		if err == nil {
			err = p.reset(access.seen)
		}
		if err != nil {
			t.Logf("the next test starts a new control plane: %v", err)
		}
		planes.release(p, err == nil)
	})
	return config
}

func (p *pool) open() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.running = true
}

func (p *pool) close() {
	p.mu.Lock()
	p.running = false
	for _, idle := range p.idle {
		p.stop(idle)
	}
	p.idle = nil
	p.mu.Unlock()
	p.stopping.Wait()
}

func (p *pool) acquire(options Options) (*plane, error) {
	key := options.key()
	p.mu.Lock()
	for {
		if !p.running {
			p.mu.Unlock()
			return nil, errors.New("call testenv.Main or testenv.Run from the TestMain of this package")
		}
		// The one used last comes first, so that the others can be stopped when another kind is needed.
		for i, idle := range slices.Backward(p.idle) {
			if idle.key == key {
				p.idle = slices.Delete(p.idle, i, i+1)
				p.mu.Unlock()
				return idle, nil
			}
		}
		if p.live < maxControlPlanes {
			break
		}
		if len(p.idle) > 0 {
			p.stop(p.idle[0])
			p.idle = p.idle[1:]
			continue
		}
		p.freed.Wait()
	}
	p.live++
	p.mu.Unlock()
	started, err := boot(options)
	if err != nil {
		p.mu.Lock()
		p.live--
		p.freed.Signal()
		p.mu.Unlock()
		return nil, err
	}
	return started, nil
}

func (p *pool) release(used *plane, clean bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if clean && p.running {
		p.idle = append(p.idle, used)
	} else {
		p.stop(used)
	}
	p.freed.Signal()
}

// stop needs the lock.
func (p *pool) stop(old *plane) {
	p.live--
	p.stopping.Go(func() { _ = old.env.Stop() })
}

type plane struct {
	key       string
	env       *envtest.Environment
	config    *rest.Config
	store     store
	baseline  map[string]record
	crds      map[string]string
	sentinels int
}

// New describes a control plane for a package that starts and stops its own.
func New(options Options) *envtest.Environment {
	env := &envtest.Environment{CRDDirectoryPaths: options.CRDPaths, ErrorIfCRDPathMissing: true}
	// With this cache, a list after a write waits up to 100ms for etcd to report its progress.
	flags := env.ControlPlane.GetAPIServer().Configure().Set("watch-cache", "false")
	if len(options.DisableAdmission) > 0 {
		flags.Append("disable-admission-plugins", options.DisableAdmission...)
	}
	return env
}

func boot(options Options) (*plane, error) {
	env := New(options)
	config, err := env.Start()
	if err != nil {
		return nil, errors.Join(err, env.Stop())
	}
	p := &plane{key: options.key(), env: env, config: config, store: newStore(env.ControlPlane.Etcd.URL)}
	if err := p.remember(); err != nil {
		return nil, errors.Join(fmt.Errorf("remember the new control plane: %w", err), env.Stop())
	}
	return p, nil
}

func (p *plane) lease() (*rest.Config, *gate) {
	access := newGate()
	config := rest.CopyConfig(p.config)
	config.RateLimiter = flowcontrol.NewFakeAlwaysRateLimiter()
	config.Wrap(access.wrap)
	return config, access
}
