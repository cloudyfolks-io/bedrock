package inventory

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"sync"
	"time"

	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/cloudyfolks-io/bedrock/internal/objectstorage"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
)

const (
	// reservations is outside the root of Distribution, which never sees it.
	reservations = "bedrock/reservations/"
	// A running write renews its reservation. One that is older than another
	// by the lifetime is of a process that died.
	reservationLifetime = 5 * time.Minute
	reservationRenewal  = time.Minute
	releaseDeadline     = 10 * time.Second
)

// Reserve records in the bucket what a running write adds, a size for each
// digest and zero for one whose size the bucket knows, and returns what the
// other writes of the same scope recorded. Each write records before it reads,
// so of two that run at once at least one sees the other, in whatever process
// they are. release removes the record.
func (b Bucket) Reserve(ctx context.Context, scope string, adds map[string]int64) (others []map[string]int64, release func(), err error) {
	var body []byte
	if adds != nil {
		if body, err = json.Marshal(adds); err != nil {
			return nil, nil, err
		}
	}
	prefix := reservations + scope + "/"
	own, release, err := b.record(ctx, prefix, body)
	if err != nil {
		return nil, nil, err
	}
	others, err = b.reserved(ctx, prefix, own)
	if err != nil {
		release()
		return nil, nil, err
	}
	return others, release, nil
}

// record writes an entry under the prefix and renews it until release is
// called.
func (b Bucket) record(ctx context.Context, prefix string, body []byte) (own string, release func(), err error) {
	own = prefix + rand.Text()
	put := func(ctx context.Context) error {
		return b.S3.PutObject(ctx, b.Endpoint, b.Region, b.Credentials, b.Name, own, body)
	}
	if err := put(ctx); err != nil {
		return "", nil, err
	}
	stop, renewing := make(chan struct{}), sync.WaitGroup{}
	renewing.Go(func() {
		ticker := time.NewTicker(reservationRenewal)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				// The write may be gone for the client and still run.
				if err := put(context.WithoutCancel(ctx)); err != nil {
					logf.FromContext(ctx).Error(err, "renew a storage reservation")
				}
			}
		}
	})
	release = sync.OnceFunc(func() {
		close(stop)
		renewing.Wait()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseDeadline)
		defer cancel()
		if err := b.remove(ctx, own); err != nil {
			logf.FromContext(ctx).Error(err, "remove a storage reservation")
		}
	})
	return own, release, nil
}

// Guard records in scope that something runs and says whether something runs
// in the scope against. Each records before it looks, so of two that start at
// once at least one sees the other, in whatever process they are.
func (b Bucket) Guard(ctx context.Context, scope, against string) (busy bool, release func(), err error) {
	prefix := reservations + scope + "/"
	own, release, err := b.record(ctx, prefix, nil)
	if err != nil {
		return false, nil, err
	}
	// The times of the store compare entries, so no clock of a process does.
	var written time.Time
	err = b.each(ctx, own, func(object s3.Object) bool {
		written = object.Modified
		return false
	})
	if err == nil && written.IsZero() {
		err = errors.New("the listing does not show the entry that was written")
	}
	if err == nil {
		err = b.each(ctx, reservations+against+"/", func(object s3.Object) bool {
			busy = written.Sub(object.Modified) <= reservationLifetime
			return !busy
		})
	}
	if err != nil {
		release()
		return false, nil, err
	}
	return busy, release, nil
}

func (b Bucket) remove(ctx context.Context, key string) error {
	return b.S3.DeleteObjects(ctx, b.Endpoint, objectstorage.Region, b.Credentials, b.Name, []s3.ObjectVersion{{Key: key}})
}

func (b Bucket) reserved(ctx context.Context, prefix, own string) ([]map[string]int64, error) {
	var found []s3.Object
	var written time.Time
	if err := b.each(ctx, prefix, func(object s3.Object) bool {
		if object.Key == own {
			written = object.Modified
		} else {
			found = append(found, object)
		}
		return true
	}); err != nil {
		return nil, err
	}
	if written.IsZero() {
		return nil, errors.New("the listing does not show the reservation that was written")
	}
	var others []map[string]int64
	for _, object := range found {
		if written.Sub(object.Modified) > reservationLifetime {
			if err := b.remove(ctx, object.Key); err != nil {
				return nil, err
			}
			continue
		}
		var adds map[string]int64
		if object.Size > 0 {
			body, err := b.get(ctx, object.Key)
			if err != nil {
				return nil, err
			}
			// Gone: its write ended, and what it added is stored by now.
			if body == nil {
				continue
			}
			if err := json.Unmarshal(body, &adds); err != nil {
				return nil, err
			}
		}
		others = append(others, adds)
	}
	return others, nil
}
