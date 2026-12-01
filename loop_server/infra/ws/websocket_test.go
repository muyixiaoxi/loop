package ws

import (
	"sync"
	"testing"
	"time"
)

func newTestServer() *Server {
	s := &Server{shardCount: 16, clientShards: make([]*clientShard, 16)}
	for i := range s.clientShards {
		s.clientShards[i] = &clientShard{clients: make(map[uint]*Client)}
	}
	return s
}

func TestClearExpiredPreservesActiveConnections(t *testing.T) {
	s := newTestServer()
	now := time.Now().Unix()
	s.Set(1, &Client{UserId: 1, LastActive: now - 30})
	s.Set(2, &Client{UserId: 2, LastActive: now})
	s.Set(3, &Client{UserId: 3, LastActive: now - 30})
	s.UpdateLastActive(3)
	s.clearExpired(now - 15)
	if s.Get(1) != nil {
		t.Fatal("expired connection was retained")
	}
	if s.Get(2) == nil || s.Get(3) == nil {
		t.Fatal("active or refreshed connection was removed")
	}
}

func TestHeartbeatConcurrentWithConnectionLifecycle(t *testing.T) {
	s := newTestServer()
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 1000; i++ {
				id := uint(i % 32)
				s.Set(id, &Client{UserId: id, LastActive: time.Now().Unix()})
				s.UpdateLastActive(id)
				s.clearExpired(time.Now().Add(-time.Hour).Unix())
				s.Get(id)
				s.Delete(id)
			}
		}()
	}
	wg.Wait()
}
