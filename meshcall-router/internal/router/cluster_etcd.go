package router

import (
	"context"
	"crypto/tls"
	"errors"
	"time"

	"go.etcd.io/etcd/api/v3/mvccpb"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.uber.org/zap"
)

// EtcdConfig reaches the etcd cluster a Router cluster keeps its shared
// state in.
type EtcdConfig struct {
	Endpoints []string
	TLS       *tls.Config
	Username  string
	Password  string
}

type etcdStore struct {
	client *clientv3.Client
}

// NewEtcdStore connects to etcd. It does not wait for etcd to answer: a
// Router started while etcd is down reports it and joins when it comes up.
func NewEtcdStore(config EtcdConfig) (ClusterStore, error) {
	if len(config.Endpoints) == 0 {
		return nil, errors.New("etcd needs at least one endpoint")
	}
	client, err := clientv3.New(clientv3.Config{
		Endpoints: config.Endpoints, TLS: config.TLS, Username: config.Username, Password: config.Password,
		DialTimeout: 5 * time.Second, DialKeepAliveTime: 10 * time.Second, DialKeepAliveTimeout: 5 * time.Second,
		Logger: zap.NewNop(),
	})
	if err != nil {
		return nil, err
	}
	return &etcdStore{client: client}, nil
}

// storeError keeps the meaning of a refusal (a lost lease) and reports
// everything else as the store being unreachable.
func storeError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, rpctypes.ErrLeaseNotFound) {
		return ErrLeaseLost
	}
	return errors.Join(ErrStoreUnavailable, err)
}

func (s *etcdStore) Grant(ctx context.Context, ttl time.Duration) (int64, error) {
	seconds := int64((ttl + time.Second - 1) / time.Second)
	response, err := s.client.Grant(ctx, seconds)
	if err != nil {
		return 0, storeError(err)
	}
	return int64(response.ID), nil
}

func (s *etcdStore) KeepAlive(ctx context.Context, lease int64) error {
	_, err := s.client.KeepAliveOnce(ctx, clientv3.LeaseID(lease))
	return storeError(err)
}

func (s *etcdStore) Revoke(ctx context.Context, lease int64) error {
	_, err := s.client.Revoke(ctx, clientv3.LeaseID(lease))
	if errors.Is(err, rpctypes.ErrLeaseNotFound) {
		return nil
	}
	return storeError(err)
}

func (s *etcdStore) Create(ctx context.Context, key string, value []byte, lease int64) (bool, error) {
	response, err := s.client.Txn(ctx).
		If(clientv3.Compare(clientv3.CreateRevision(key), "=", 0)).
		Then(clientv3.OpPut(key, string(value), clientv3.WithLease(clientv3.LeaseID(lease)))).
		Commit()
	if err != nil {
		return false, storeError(err)
	}
	return response.Succeeded, nil
}

func (s *etcdStore) Update(ctx context.Context, key string, value []byte, lease int64) (bool, error) {
	response, err := s.client.Txn(ctx).
		If(clientv3.Compare(clientv3.CreateRevision(key), ">", 0), clientv3.Compare(clientv3.LeaseValue(key), "=", clientv3.LeaseID(lease))).
		Then(clientv3.OpPut(key, string(value), clientv3.WithLease(clientv3.LeaseID(lease)))).
		Commit()
	if err != nil {
		return false, storeError(err)
	}
	return response.Succeeded, nil
}

func (s *etcdStore) Delete(ctx context.Context, key string, lease int64) (bool, error) {
	response, err := s.client.Txn(ctx).
		If(clientv3.Compare(clientv3.CreateRevision(key), ">", 0), clientv3.Compare(clientv3.LeaseValue(key), "=", clientv3.LeaseID(lease))).
		Then(clientv3.OpDelete(key)).
		Commit()
	if err != nil {
		return false, storeError(err)
	}
	return response.Succeeded, nil
}

func (s *etcdStore) Put(ctx context.Context, key string, value []byte) error {
	_, err := s.client.Put(ctx, key, string(value))
	return storeError(err)
}

func (s *etcdStore) PutIfExists(ctx context.Context, key string, value []byte) (bool, error) {
	response, err := s.client.Txn(ctx).
		If(clientv3.Compare(clientv3.CreateRevision(key), ">", 0)).
		Then(clientv3.OpPut(key, string(value))).
		Commit()
	if err != nil {
		return false, storeError(err)
	}
	return response.Succeeded, nil
}

func (s *etcdStore) CompareAndPut(ctx context.Context, key string, expected, value []byte) (bool, error) {
	response, err := s.client.Txn(ctx).
		If(
			clientv3.Compare(clientv3.CreateRevision(key), ">", 0),
			clientv3.Compare(clientv3.Value(key), "=", string(expected)),
		).
		Then(clientv3.OpPut(key, string(value))).
		Commit()
	if err != nil {
		return false, storeError(err)
	}
	return response.Succeeded, nil
}

func (s *etcdStore) Get(ctx context.Context, key string) ([]byte, bool, error) {
	response, err := s.client.Get(ctx, key)
	if err != nil {
		return nil, false, storeError(err)
	}
	if len(response.Kvs) == 0 {
		return nil, false, nil
	}
	return response.Kvs[0].Value, true, nil
}

func (s *etcdStore) DeleteKey(ctx context.Context, key string) error {
	_, err := s.client.Delete(ctx, key)
	return storeError(err)
}

func (s *etcdStore) List(ctx context.Context, prefix string) ([]StoreKV, int64, error) {
	response, err := s.client.Get(ctx, prefix, clientv3.WithPrefix())
	if err != nil {
		return nil, 0, storeError(err)
	}
	out := make([]StoreKV, 0, len(response.Kvs))
	for _, kv := range response.Kvs {
		out = append(out, StoreKV{Key: string(kv.Key), Value: kv.Value})
	}
	return out, response.Header.Revision, nil
}

func (s *etcdStore) Watch(ctx context.Context, prefix string, after int64) <-chan StoreWatch {
	out := make(chan StoreWatch, 64)
	ctx, cancel := context.WithCancel(clientv3.WithRequireLeader(ctx))
	responses := s.client.Watch(ctx, prefix, clientv3.WithPrefix(), clientv3.WithRev(after+1))
	go func() {
		defer cancel()
		defer close(out)
		for response := range responses {
			if err := response.Err(); err != nil {
				out <- StoreWatch{Err: storeError(err)}
				return
			}
			if len(response.Events) == 0 {
				continue // progress notification
			}
			var batch StoreWatch
			for _, e := range response.Events {
				batch.Events = append(batch.Events, StoreEvent{Delete: e.Type == mvccpb.DELETE, Key: string(e.Kv.Key), Value: e.Kv.Value})
				batch.Revision = e.Kv.ModRevision // the header's may be later than what was delivered
			}
			select {
			case out <- batch:
			case <-ctx.Done():
				return
			}
		}
		out <- StoreWatch{Err: storeError(errors.New("watch ended"))}
	}()
	return out
}

func (s *etcdStore) Close() error { return s.client.Close() }
