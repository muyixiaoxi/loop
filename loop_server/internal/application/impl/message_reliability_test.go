package impl

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	redisclient "github.com/go-redis/redis/v8"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"loop_server/infra/consts"
	rediskeys "loop_server/infra/redis"
	"loop_server/infra/vars"
	"loop_server/internal/domain"
	domainimpl "loop_server/internal/domain/impl"
	"loop_server/internal/model/dto"
	"loop_server/internal/model/po"
	repoimpl "loop_server/internal/repository/impl"
	"loop_server/pkg/request"
)

type membershipStub struct {
	domain.GroupDomain
	member bool
}

func (m *membershipStub) GetGroupShipByUserId(_ context.Context, groupID, userID uint) (*dto.GroupShip, error) {
	if !m.member {
		return &dto.GroupShip{}, nil
	}
	return &dto.GroupShip{ID: 1, GroupId: groupID, UserId: userID, Role: consts.GroupRoleMember}, nil
}

func (m *membershipStub) GetGroupById(context.Context, uint) (*dto.Group, error) {
	return &dto.Group{}, nil
}

func (m *membershipStub) GetGroupUserId(context.Context, uint) ([]uint, error) { return nil, nil }

type messageIdentityStub struct {
	domain.ImDomain
	saved       *po.GroupMessage
	ack         *dto.Ack
	offlineAcks []*dto.Ack
}

func (m *messageIdentityStub) SaveGroupMessage(_ context.Context, message *po.GroupMessage) error {
	m.saved = message
	return nil
}
func (m *messageIdentityStub) SendGroupMessage(context.Context, *dto.GroupMessage, []uint) error {
	return nil
}
func (m *messageIdentityStub) SendAck(context.Context, *dto.Ack) error { return nil }
func (m *messageIdentityStub) HandleAck(_ context.Context, ack *dto.Ack) error {
	m.ack = ack
	return nil
}
func (m *messageIdentityStub) HandleOfflineGroupMessage(_ context.Context, acks []*dto.Ack) error {
	m.offlineAcks = acks
	return nil
}

func TestGroupMessagesAndAcksUseAuthenticatedIdentity(t *testing.T) {
	for _, member := range []bool{true, false} {
		t.Run(map[bool]string{true: "member", false: "outsider"}[member], func(t *testing.T) {
			im := &messageIdentityStub{}
			app := NewImAppImpl(nil, im, &membershipStub{member: member}, nil, nil)
			ctx := messageTestContext(2)
			body, _ := json.Marshal(&dto.GroupMessage{SeqId: "message", SenderId: 99, ReceiverId: 10})
			err := app.handlerGroupMessage(ctx, &dto.Message{Data: body})
			if member && (err != nil || im.saved == nil || im.saved.SenderId != 2) {
				t.Fatalf("sender identity was not bound: %v %+v", err, im.saved)
			}
			if !member && (!errors.Is(err, consts.ErrNoPermission) || im.saved != nil) {
				t.Fatal("outsider could write a group message")
			}
			body, _ = json.Marshal(&dto.Ack{SeqId: "message", SenderId: 99, ReceiverId: 10, IsGroup: true})
			err = app.handlerAck(ctx, &dto.Message{Data: body})
			if member && (err != nil || im.ack == nil || im.ack.SenderId != 2) {
				t.Fatal("ACK identity was not bound")
			}
			if !member && (!errors.Is(err, consts.ErrNoPermission) || im.ack != nil) {
				t.Fatal("outsider could acknowledge group messages")
			}
			err = app.SubmitOfflineMessage(ctx, 2, []*dto.Ack{{SeqId: "message", SenderId: 99, ReceiverId: 10, IsGroup: true}})
			if member && (err != nil || len(im.offlineAcks) != 1 || im.offlineAcks[0].SenderId != 2) {
				t.Fatal("offline ACK identity was not bound")
			}
			if !member && (!errors.Is(err, consts.ErrNoPermission) || len(im.offlineAcks) != 0) {
				t.Fatal("outsider could update group progress")
			}
		})
	}
}

func messageTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	if err := db.AutoMigrate(&po.Group{}, &po.GroupShip{}, &po.GroupMessage{}); err != nil {
		t.Fatal(err)
	}
	return db
}

func messageTestContext(userID uint) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set(request.CtxUserIDKey, userID)
	return c
}

func TestExitGroupOnlyRemovesCurrentMembership(t *testing.T) {
	for _, tc := range []struct {
		name    string
		userID  uint
		allowed bool
	}{
		{"member", 2, true}, {"admin", 3, true}, {"owner", 1, false}, {"outsider", 9, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := messageTestDB(t)
			groups := []po.Group{{Model: gorm.Model{ID: 10}, OwnerId: 1}, {Model: gorm.Model{ID: 20}, OwnerId: 2}}
			if err := db.Create(&groups).Error; err != nil {
				t.Fatal(err)
			}
			ships := []po.GroupShip{{GroupId: 10, UserId: 1, Role: 3}, {GroupId: 10, UserId: 2, Role: 1}, {GroupId: 10, UserId: 3, Role: 2}, {GroupId: 20, UserId: 2, Role: 3}}
			if err := db.Create(&ships).Error; err != nil {
				t.Fatal(err)
			}
			group := domainimpl.NewGroupDomainImpl(repoimpl.NewGroupRepoImpl(db))
			app := NewGroupAppImpl(group, nil, nil)
			err := app.ExitGroup(messageTestContext(tc.userID), 10)
			if tc.allowed && err != nil {
				t.Fatal(err)
			}
			if !tc.allowed && !errors.Is(err, consts.ErrNoPermission) {
				t.Fatalf("expected denied exit, got %v", err)
			}
			var groupCount, shipCount int64
			db.Model(&po.Group{}).Count(&groupCount)
			db.Model(&po.GroupShip{}).Count(&shipCount)
			wantShips := int64(4)
			if tc.allowed {
				wantShips--
			}
			if groupCount != 2 || shipCount != wantShips {
				t.Fatalf("groups=%d memberships=%d; expected 2/%d", groupCount, shipCount, wantShips)
			}
			var retained int64
			db.Model(&po.GroupShip{}).Where("group_id = ? AND user_id = ?", 20, 2).Count(&retained)
			if retained != 1 {
				t.Fatal("membership in another group changed")
			}
			if tc.allowed {
				db.Model(&po.GroupShip{}).Where("group_id = ? AND user_id = ?", 10, tc.userID).Count(&retained)
				if retained != 0 {
					t.Fatal("current membership was not removed")
				}
			}
		})
	}
}

func TestOfflinePrivateConfirmationKeepsUnconfirmedMessages(t *testing.T) {
	server := miniredis.RunT(t)
	client := redisclient.NewClient(&redisclient.Options{Addr: server.Addr()})
	previous := vars.Redis
	vars.Redis = client
	t.Cleanup(func() { vars.Redis = previous; client.Close() })
	db := messageTestDB(t)
	im := domainimpl.NewImDomainImpl(repoimpl.NewImRepoImpl(db))
	app := NewImAppImpl(nil, im, nil, nil, nil)
	ctx := messageTestContext(2)
	for _, message := range []*dto.PrivateMessage{
		{SeqId: "a", SenderId: 1, ReceiverId: 2, SendTime: 1},
		{SeqId: "b", SenderId: 1, ReceiverId: 2, SendTime: 2},
		{SeqId: "a", SenderId: 1, ReceiverId: 3, SendTime: 1},
	} {
		if err := im.HandleOfflinePrivateMessage(ctx, message); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.SubmitOfflineMessage(ctx, 2, []*dto.Ack{{SeqId: "a", SenderId: 3}}); err != nil {
		t.Fatal(err)
	}
	check := func(userID uint, want string) {
		t.Helper()
		messages, err := im.GetOfflinePrivateMessage(ctx, userID)
		if err != nil || len(messages) != 1 {
			t.Fatalf("user %d messages=%d error=%v", userID, len(messages), err)
		}
		var message dto.PrivateMessage
		if err := json.Unmarshal(messages[0].Data, &message); err != nil {
			t.Fatal(err)
		}
		if message.SeqId != want {
			t.Fatalf("user %d retained %q; want %q", userID, message.SeqId, want)
		}
	}
	check(2, "b")
	check(3, "a")
	if err := app.SubmitOfflineMessage(ctx, 2, nil); err != nil {
		t.Fatal(err)
	}
	check(2, "b")
	// 重复确认也不能删除后来到达的未确认消息。
	if err := app.SubmitOfflineMessage(ctx, 2, []*dto.Ack{{SeqId: "a"}}); err != nil {
		t.Fatal(err)
	}
	check(2, "b")
}

func TestOfflineGroupConfirmationCleansOnlyConfirmedQueueEntries(t *testing.T) {
	server := miniredis.RunT(t)
	client := redisclient.NewClient(&redisclient.Options{Addr: server.Addr()})
	previous := vars.Redis
	vars.Redis = client
	t.Cleanup(func() { vars.Redis = previous; client.Close() })
	db := messageTestDB(t)
	messages := []po.GroupMessage{
		{Model: gorm.Model{ID: 1}, GroupId: 10, SenderId: 1, SeqId: "a"},
		{Model: gorm.Model{ID: 2}, GroupId: 10, SenderId: 1, SeqId: "b"},
		{Model: gorm.Model{ID: 3}, GroupId: 10, SenderId: 1, SeqId: "c"},
	}
	if err := db.Create(&messages).Error; err != nil {
		t.Fatal(err)
	}
	ships := []po.GroupShip{{GroupId: 10, UserId: 2, Role: 1}, {GroupId: 10, UserId: 3, Role: 1}, {GroupId: 20, UserId: 2, Role: 1}}
	if err := db.Create(&ships).Error; err != nil {
		t.Fatal(err)
	}
	ctx := messageTestContext(2)
	list, hash := rediskeys.GetGroupAckListKey(2, 10), rediskeys.GetGroupAckStatusKey(2, 10)
	client.RPush(ctx, list, "a", "a", "b", "c")
	client.HSet(ctx, hash, "b", "pending", "c", "pending")
	client.Expire(ctx, list, time.Hour)
	client.Expire(ctx, hash, time.Hour)
	otherUser, otherGroup := rediskeys.GetGroupAckListKey(3, 10), rediskeys.GetGroupAckListKey(2, 20)
	client.RPush(ctx, otherUser, "a")
	client.RPush(ctx, otherGroup, "a")
	im := domainimpl.NewImDomainImpl(repoimpl.NewImRepoImpl(db))
	group := domainimpl.NewGroupDomainImpl(repoimpl.NewGroupRepoImpl(db))
	app := NewImAppImpl(nil, im, group, nil, nil)
	for _, seq := range []string{"b", "b", "a"} {
		if err := app.SubmitOfflineMessage(ctx, 2, []*dto.Ack{{SeqId: seq, SenderId: 99, ReceiverId: 10, IsGroup: true}}); err != nil {
			t.Fatal(err)
		}
	}
	remaining, err := client.LRange(ctx, list, 0, -1).Result()
	if err != nil || len(remaining) != 1 || remaining[0] != "c" {
		t.Fatalf("remaining queue=%v error=%v", remaining, err)
	}
	if client.HExists(ctx, hash, "a").Val() || client.HExists(ctx, hash, "b").Val() || client.HGet(ctx, hash, "c").Val() != "pending" {
		t.Fatal("ACK states were not scoped to confirmed messages")
	}
	if client.TTL(ctx, list).Val() <= 0 {
		t.Fatal("queue TTL was lost")
	}
	if client.LLen(ctx, otherUser).Val() != 1 || client.LLen(ctx, otherGroup).Val() != 1 {
		t.Fatal("another user or group queue changed")
	}
	var rows []po.GroupShip
	db.Order("id").Find(&rows)
	if rows[0].LastAckSeqId != "b" || rows[1].LastAckSeqId != "" || rows[2].LastAckSeqId != "" {
		t.Fatalf("unexpected persisted cursors: %+v", rows)
	}
}
