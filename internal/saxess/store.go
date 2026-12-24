package saxess

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	stateKey = "state.json"
	// Far below the 1 MiB of a Secret.
	// shortcut: one Secret fits a small operator roster, shard storage before
	// supporting large directories or long-lived approval history.
	maxStateSize = 512 << 10
)

var (
	errInvalidState = errors.New("invalid sAxess state Secret")
	ErrStateFull    = errors.New("sAxess state exceeds storage limit")
)

// Another replica writes the same Secret, so a write can lose several times.
var writeBackoff = wait.Backoff{Steps: 10, Duration: 10 * time.Millisecond, Factor: 1.5, Jitter: 0.5}

// SecretStore uses a dedicated Secret. Pass an uncached reader and grant the
// writer get/update access only to that Secret.
type SecretStore struct {
	reader client.Reader
	writer client.Writer
	key    client.ObjectKey
	create bool
	// One write of this process at a time, so that it never conflicts with itself.
	mu sync.Mutex
}

func NewSecretStore(reader client.Reader, writer client.Writer, key client.ObjectKey) *SecretStore {
	return &SecretStore{reader: reader, writer: writer, key: key}
}

// CreateIfMissing makes the store create its Secret with an empty state, which
// needs create access to Secrets in its namespace.
func (s *SecretStore) CreateIfMissing() *SecretStore {
	s.create = true
	return s
}

func (s *SecretStore) View(ctx context.Context, view func(*State) error) error {
	_, state, err := s.load(ctx)
	if err != nil {
		return err
	}
	return view(state)
}

// Update commits state using the Secret's resource version. Apply may run more
// than once and must not perform side effects outside state.
func (s *SecretStore) Update(ctx context.Context, apply func(*State) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return retry.OnError(writeBackoff, apierrors.IsConflict, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		secret, state, err := s.load(ctx)
		if err != nil {
			return err
		}
		if err := apply(state); err != nil {
			return err
		}
		next, err := encodeState(state, len(secret.Data[stateKey]))
		if err != nil {
			return err
		}
		secret.Data[stateKey] = next
		return s.writer.Update(ctx, secret)
	})
}

// encodeState drops the oldest approval history of a state over the limit. A
// state that is still over it may only shrink, so that a revocation always fits.
func encodeState(state *State, current int) ([]byte, error) {
	next, err := json.Marshal(state)
	if err != nil || len(next) <= maxStateSize {
		return next, err
	}
	var history []string
	for id := range state.Audit {
		if c, live := state.Challenges[id]; !live || c.State == ChallengeConsumed {
			history = append(history, id)
		}
	}
	slices.SortFunc(history, func(a, b string) int { return state.Audit[a].ApprovedAt.Compare(state.Audit[b].ApprovedAt) })
	for excess := len(next) - maxStateSize; excess > 0 && len(history) > 0; history = history[1:] {
		record, err := json.Marshal(state.Audit[history[0]])
		if err != nil {
			return nil, err
		}
		excess -= len(record)
		delete(state.Audit, history[0])
	}
	if next, err = json.Marshal(state); err != nil {
		return nil, err
	}
	if len(next) > maxStateSize && len(next) > current {
		return nil, ErrStateFull
	}
	return next, nil
}

func (s *SecretStore) load(ctx context.Context) (*corev1.Secret, *State, error) {
	var secret corev1.Secret
	err := s.reader.Get(ctx, s.key, &secret)
	if apierrors.IsNotFound(err) && s.create {
		secret = corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: s.key.Namespace, Name: s.key.Name},
			Data:       map[string][]byte{stateKey: []byte("{}")},
		}
		if err = s.writer.Create(ctx, &secret); apierrors.IsAlreadyExists(err) {
			err = s.reader.Get(ctx, s.key, &secret)
		}
	}
	if err != nil {
		return nil, nil, err
	}
	var state *State
	if err := json.Unmarshal(secret.Data[stateKey], &state); err != nil || state == nil {
		return nil, nil, errInvalidState
	}
	return &secret, state, nil
}
