package impl

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"loop_server/infra/consts"
	"loop_server/internal/domain"
	"loop_server/internal/model/dto"
	"loop_server/pkg/request"
)

type friendLookupStub struct {
	domain.FriendDomain
	isFriend bool
	err      error
	calls    int
}

func (f *friendLookupStub) IsFriend(context.Context, uint, uint) (bool, error) {
	f.calls++
	return f.isFriend, f.err
}

type privateDeliveryStub struct {
	domain.ImDomain
	delivered bool
}

func (d *privateDeliveryStub) IsOnline(context.Context, uint) bool { return true }

func (d *privateDeliveryStub) HandleOnlinePrivateMessage(context.Context, *dto.PrivateMessage) (bool, error) {
	d.delivered = true
	return true, nil
}

func TestPrivateMessageFriendFilter(t *testing.T) {
	lookupErr := errors.New("friend lookup unavailable")
	for _, tc := range []struct {
		name      string
		receiver  uint
		isFriend  bool
		lookupErr error
		wantSend  bool
		wantCalls int
	}{
		{name: "friend is delivered", receiver: 2, isFriend: true, wantSend: true, wantCalls: 1},
		{name: "nonfriend is blocked", receiver: 2, wantCalls: 1},
		{name: "self is blocked", receiver: 1},
		{name: "lookup failure is returned", receiver: 2, lookupErr: lookupErr, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Set(request.CtxUserIDKey, uint(1))
			friends := &friendLookupStub{isFriend: tc.isFriend, err: tc.lookupErr}
			delivery := &privateDeliveryStub{}
			app := NewImAppImpl(nil, delivery, nil, nil, friends)
			body, err := json.Marshal(&dto.PrivateMessage{SeqId: "message-1", SenderId: 1, ReceiverId: tc.receiver})
			if err != nil {
				t.Fatal(err)
			}
			message, err := json.Marshal(&dto.Message{Cmd: consts.WsMessageCmdPrivateMessage, Data: body})
			if err != nil {
				t.Fatal(err)
			}
			err = app.HandleMessage(ctx, 1, message)
			if !errors.Is(err, tc.lookupErr) {
				t.Fatalf("error = %v; want %v", err, tc.lookupErr)
			}
			if delivery.delivered != tc.wantSend || friends.calls != tc.wantCalls {
				t.Fatalf("delivered=%v, lookups=%d; want %v, %d", delivery.delivered, friends.calls, tc.wantSend, tc.wantCalls)
			}
		})
	}
}
