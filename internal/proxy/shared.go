package proxy

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"sync"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// Every open connection with its own attributes costs a review in each
	// interval, and two for a WebSocket to a pod.
	accessCheckQPS    = 200
	accessCheckBurst  = 400
	accessReadTimeout = 10 * time.Second
)

// accessChecks is the client of the reviews of open connections. It has its own
// limiter, so that they do not hold up the requests of users.
func accessChecks(cfg *rest.Config, scheme *runtime.Scheme) (client.Client, error) {
	own := rest.CopyConfig(cfg)
	own.QPS, own.Burst = accessCheckQPS, accessCheckBurst
	reader, err := client.New(own, client.Options{Scheme: scheme})
	if err != nil {
		return nil, err
	}
	// Half an interval: a connection alone reads afresh at every check.
	return shareAnswers(reader, accessCheckEvery/2), nil
}

// sharedAnswers reads and reviews once for all who ask the same within life.
type sharedAnswers struct {
	client.Client
	life    time.Duration
	mu      sync.Mutex
	answers map[string]sharedAnswer
	pruned  time.Time
}

type sharedAnswer struct {
	until time.Time
	read  func() (any, error)
}

func shareAnswers(c client.Client, life time.Duration) client.Client {
	return &sharedAnswers{Client: c, life: life, answers: map[string]sharedAnswer{}}
}

func (s *sharedAnswers) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return s.object(ctx, fmt.Sprintf("get %T %s", obj, key), obj, func(ctx context.Context, into runtime.Object) error {
		return s.Client.Get(ctx, key, into.(client.Object), opts...)
	})
}

func (s *sharedAnswers) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	namespace := (&client.ListOptions{}).ApplyOptions(opts).Namespace
	return s.object(ctx, fmt.Sprintf("list %T %s", list, namespace), list, func(ctx context.Context, into runtime.Object) error {
		return s.Client.List(ctx, into.(client.ObjectList), opts...)
	})
}

func (s *sharedAnswers) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	review, isReview := obj.(*authorizationv1.SubjectAccessReview)
	if !isReview {
		return s.Client.Create(ctx, obj, opts...)
	}
	key := fmt.Sprintf("review %q %q %+v", review.Spec.User, review.Spec.Groups, *review.Spec.ResourceAttributes)
	return s.object(ctx, key, review, func(ctx context.Context, into runtime.Object) error {
		return s.Client.Create(ctx, into.(client.Object), opts...)
	})
}

// object fills obj with the shared answer to key.
func (s *sharedAnswers) object(ctx context.Context, key string, obj runtime.Object, read func(context.Context, runtime.Object) error) error {
	answer, err := s.once(key, func() (any, error) {
		// The others wait for it too, so it does not end with the first who asked.
		bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), accessReadTimeout)
		defer cancel()
		into := obj.DeepCopyObject()
		return into, read(bounded, into)
	})
	if err != nil {
		return err
	}
	reflect.ValueOf(obj).Elem().Set(reflect.ValueOf(answer.(runtime.Object).DeepCopyObject()).Elem())
	return nil
}

func (s *sharedAnswers) once(key string, read func() (any, error)) (any, error) {
	s.mu.Lock()
	now := time.Now()
	if now.Sub(s.pruned) >= s.life {
		maps.DeleteFunc(s.answers, func(_ string, answer sharedAnswer) bool { return !now.Before(answer.until) })
		s.pruned = now
	}
	answer, found := s.answers[key]
	if !found || !now.Before(answer.until) {
		answer = sharedAnswer{until: now.Add(s.life), read: sync.OnceValues(read)}
		s.answers[key] = answer
	}
	s.mu.Unlock()
	return answer.read()
}
