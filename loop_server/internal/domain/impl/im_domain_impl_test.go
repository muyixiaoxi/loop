package impl

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	redisclient "github.com/go-redis/redis/v8"
	"github.com/gorilla/websocket"
	rediskeys "loop_server/infra/redis"
	"loop_server/infra/vars"
	"loop_server/infra/ws"
	"loop_server/internal/model/dto"
	"loop_server/internal/repository"
)

func TestMain(m *testing.M) {
	server, err := miniredis.Run()
	if err != nil {
		panic(err)
	}
	vars.Redis = redisclient.NewClient(&redisclient.Options{Addr: server.Addr()})
	vars.Ws = ws.NewWsServer(16, time.Hour, time.Hour)
	code := m.Run()
	vars.Redis.Close()
	server.Close()
	os.Exit(code)
}

type ackRepository struct {
	repository.ImRepo
	mu        sync.Mutex
	fail      bool
	sequences []string
}

func (r *ackRepository) UpdateGroupMessageLastSeqId(_ context.Context, _, _ uint, seq string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail {
		return errors.New("database unavailable")
	}
	r.sequences = append(r.sequences, seq)
	return nil
}

func seedAckQueue(t *testing.T, userID, groupID uint, sequences ...string) (string, string) {
	t.Helper()
	list := rediskeys.GetGroupAckListKey(userID, groupID)
	hash := rediskeys.GetGroupAckStatusKey(userID, groupID)
	for _, seq := range sequences {
		if err := vars.Redis.RPush(context.Background(), list, seq).Err(); err != nil {
			t.Fatal(err)
		}
		if err := vars.Redis.HSet(context.Background(), hash, seq, "pending").Err(); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { vars.Redis.Del(context.Background(), list, hash) })
	return list, hash
}

func TestGroupAckOutOfOrderAndDuplicate(t *testing.T) {
	ctx := context.Background()
	repo := &ackRepository{}
	im := NewImDomainImpl(repo)
	list, hash := seedAckQueue(t, 101, 10, "a", "b")
	if err := im.groupAck(ctx, &dto.Ack{SenderId: 101, ReceiverId: 10, SeqId: "b"}); err != nil {
		t.Fatal(err)
	}
	if vars.Redis.LLen(ctx, list).Val() != 2 || len(repo.sequences) != 0 {
		t.Fatal("cursor skipped an unacknowledged message")
	}
	if err := im.groupAck(ctx, &dto.Ack{SenderId: 101, ReceiverId: 10, SeqId: "a"}); err != nil {
		t.Fatal(err)
	}
	if len(repo.sequences) != 1 || repo.sequences[0] != "b" || vars.Redis.LLen(ctx, list).Val() != 0 {
		t.Fatalf("unexpected progress: %+v", repo.sequences)
	}
	if err := im.groupAck(ctx, &dto.Ack{SenderId: 101, ReceiverId: 10, SeqId: "b"}); err != nil {
		t.Fatal(err)
	}
	if vars.Redis.HExists(ctx, hash, "b").Val() {
		t.Fatal("duplicate ACK recreated stale state")
	}
}

func TestGroupAckDatabaseFailureRetainsQueue(t *testing.T) {
	ctx := context.Background()
	repo := &ackRepository{fail: true}
	im := NewImDomainImpl(repo)
	list, _ := seedAckQueue(t, 102, 10, "a")
	ack := &dto.Ack{SenderId: 102, ReceiverId: 10, SeqId: "a"}
	if err := im.groupAck(ctx, ack); err == nil {
		t.Fatal("database failure was hidden")
	}
	if vars.Redis.LLen(ctx, list).Val() != 1 {
		t.Fatal("queue was consumed before cursor persistence")
	}
	repo.fail = false
	if err := im.groupAck(ctx, ack); err != nil {
		t.Fatal(err)
	}
	if len(repo.sequences) != 1 || vars.Redis.LLen(ctx, list).Val() != 0 {
		t.Fatal("retry did not recover cursor persistence")
	}
}

func TestGroupAckCleansHistoricalDuplicateEntries(t *testing.T) {
	ctx := context.Background()
	repo := &ackRepository{}
	im := NewImDomainImpl(repo)
	list, _ := seedAckQueue(t, 103, 10, "a", "a", "b")
	if err := im.groupAck(ctx, &dto.Ack{SenderId: 103, ReceiverId: 10, SeqId: "b"}); err != nil {
		t.Fatal(err)
	}
	if err := im.groupAck(ctx, &dto.Ack{SenderId: 103, ReceiverId: 10, SeqId: "a"}); err != nil {
		t.Fatal(err)
	}
	if vars.Redis.LLen(ctx, list).Val() != 0 || len(repo.sequences) != 1 || repo.sequences[0] != "b" {
		t.Fatal("historical duplicate blocked progress")
	}
}

func TestGroupRetryDoesNotAppendQueueEntries(t *testing.T) {
	ready := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connection, err := ws.Upgrade.Upgrade(w, r, nil)
		if err == nil {
			ready <- connection
		}
	}))
	defer server.Close()
	remote, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Close()
	connection := <-ready
	vars.Ws.Set(104, &ws.Client{UserId: 104, Conn: connection, LastActive: time.Now().Unix()})
	defer vars.Ws.Delete(104)
	ctx := context.Background()
	list := rediskeys.GetGroupAckListKey(104, 10)
	hash := rediskeys.GetGroupAckStatusKey(104, 10)
	defer vars.Redis.Del(ctx, list, hash)
	im := NewImDomainImpl(&ackRepository{})
	if err := im.sendGroupMessage(ctx, 104, 10, "retry", []byte(`{"message":"test"}`), 1); err != nil {
		t.Fatal(err)
	}
	remote.SetReadDeadline(time.Now().Add(4 * time.Second))
	for i := 0; i < 2; i++ {
		if _, _, err := remote.ReadMessage(); err != nil {
			t.Fatal(err)
		}
	}
	if count := vars.Redis.LLen(ctx, list).Val(); count != 1 {
		t.Fatalf("retry appended duplicate queue entries: %d", count)
	}
}
