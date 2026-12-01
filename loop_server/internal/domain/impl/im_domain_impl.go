package impl

import (
	"context"
	"encoding/json"
	"errors"
	redis2 "github.com/go-redis/redis/v8"
	"log/slog"
	"loop_server/infra/consts"
	"loop_server/infra/redis"
	"loop_server/infra/vars"
	"loop_server/internal/model/dto"
	"loop_server/internal/model/po"
	"loop_server/internal/repository"
	"time"
)

type imDomainImpl struct {
	imRepo repository.ImRepo
}

func NewImDomainImpl(imRepo repository.ImRepo) *imDomainImpl {
	return &imDomainImpl{imRepo: imRepo}
}

func (i *imDomainImpl) IsOnline(ctx context.Context, userId uint) bool {
	is, _ := vars.Redis.SIsMember(ctx, redis.GetOnlineUserKey(), userId).Result()
	return is
}

func (i *imDomainImpl) HandleHeartbeat(ctx context.Context, curUserId uint, msgByte []byte) error {
	vars.Ws.UpdateLastActive(curUserId)
	if err := vars.Ws.SendMessage(curUserId, msgByte); err != nil {
		return err
	}
	return nil
}

func (i *imDomainImpl) HandleOnlinePrivateMessage(ctx context.Context, pMsg *dto.PrivateMessage) (bool, error) {
	pMsgByte, err := json.Marshal(pMsg)
	if err != nil {
		slog.Error("internal/domain/impl/im_domain_impl.go json.Marshal(pMsg) err:", err)
		return false, err
	}

	msg := &dto.Message{
		Cmd:  consts.WsMessageCmdPrivateMessage,
		Data: pMsgByte,
	}
	msgByte, err := json.Marshal(msg)
	if err != nil {
		slog.Error("internal/domain/impl/im_domain_impl.go json.Marshal(msg) err:", err)
		return false, err
	}

	err = vars.Ws.SendMessage(pMsg.ReceiverId, msgByte)
	if err != nil {
		return false, err
	}
	return true, nil
}

func (i *imDomainImpl) HandleOfflinePrivateMessage(ctx context.Context, pMsg *dto.PrivateMessage) error {
	pMsgByte, err := json.Marshal(pMsg)
	if err != nil {
		slog.Error("internal/domain/impl/im_domain_impl.go json.Marshal(pMsg) err:", err)
		return err
	}
	msg := &dto.Message{
		Cmd:  consts.WsMessageCmdPrivateMessage,
		Data: pMsgByte,
	}
	msgByte, err := json.Marshal(msg)
	if err != nil {
		slog.Error("internal/domain/impl/im_domain_impl.go json.Marshal(msg) err:", err)
		return err
	}

	return vars.Redis.ZAdd(ctx, redis.GetUserChatKey(pMsg.ReceiverId), &redis2.Z{
		Score:  float64(pMsg.SendTime),
		Member: msgByte,
	}).Err()
}

func (i *imDomainImpl) HandleAck(ctx context.Context, ack *dto.Ack) error {
	if ack.IsGroup {
		return i.groupAck(ctx, ack)
	}
	return i.SendAck(ctx, ack)
}

func (i *imDomainImpl) groupAck(ctx context.Context, ack *dto.Ack) error {
	listKey := redis.GetGroupAckListKey(ack.SenderId, ack.ReceiverId)
	hashKey := redis.GetGroupAckStatusKey(ack.SenderId, ack.ReceiverId)

	// 先标记并读取连续确认前缀，数据库持久化成功前不移除队列。
	prefix, err := vars.Redis.Eval(ctx, `
        if redis.call('HEXISTS', KEYS[2], ARGV[1]) == 1 then
            redis.call('HSET', KEYS[2], ARGV[1], 'acknowledged')
        end
        local prefix = {}
        for _, seq in ipairs(redis.call('LRANGE', KEYS[1], 0, -1)) do
            if redis.call('HGET', KEYS[2], seq) ~= 'acknowledged' then
                break
            end
            table.insert(prefix, seq)
        end
        return prefix
    `, []string{listKey, hashKey}, ack.SeqId).StringSlice()
	if err != nil {
		return err
	}
	if len(prefix) == 0 {
		return nil
	}
	if err := i.imRepo.UpdateGroupMessageLastSeqId(ctx, ack.ReceiverId, ack.SenderId, prefix[len(prefix)-1]); err != nil {
		return err
	}
	arguments := make([]interface{}, len(prefix))
	for index, seq := range prefix {
		arguments[index] = seq
	}
	// 只清理本轮已持久化的前缀，兼容历史队列中重复的消息 ID。
	return vars.Redis.Eval(ctx, `
        local removed = {}
        for _, seq in ipairs(ARGV) do
            if redis.call('LINDEX', KEYS[1], 0) ~= seq or
               redis.call('HGET', KEYS[2], seq) ~= 'acknowledged' then
                break
            end
            redis.call('LPOP', KEYS[1])
            removed[seq] = true
        end
        for seq, _ in pairs(removed) do
            redis.call('HDEL', KEYS[2], seq)
        end
        return 1
    `, []string{listKey, hashKey}, arguments...).Err()
}

func (i *imDomainImpl) SendAck(ctx context.Context, ack *dto.Ack) error {
	ackByte, err := json.Marshal(ack)
	if err != nil {
		slog.Error("imDomainImpl json.Marshal(pMsg) err:", err)
		return err
	}
	msg := &dto.Message{Cmd: consts.WsMessageCmdAck, Data: ackByte}
	msgByte, _ := json.Marshal(msg)
	err = vars.Ws.SendMessage(ack.ReceiverId, msgByte)
	if err != nil {
		return err
	}
	return nil
}

func (i *imDomainImpl) SendGroupMessage(ctx context.Context, pMsg *dto.GroupMessage, userIds []uint) error {
	pMsgByte, err := json.Marshal(pMsg)
	if err != nil {
		slog.Error("internal/domain/impl/im_domain_impl.go json.Marshal(pMsg) err:", err)
		return err
	}
	msg := &dto.Message{
		Cmd:  consts.WsMessageCmdGroupMessage,
		Data: pMsgByte,
	}
	msgByte, err := json.Marshal(msg)
	if err != nil {
		slog.Error("internal/domain/impl/im_domain_impl.go json.Marshal(msg) err:", err)
		return err
	}
	if err != nil {
		return err
	}
	var deliveryErr error
	for _, userId := range userIds {
		if userId == pMsg.SenderId {
			continue
		}
		if vars.Ws.Get(userId) != nil {
			if err := i.sendGroupMessage(ctx, userId, pMsg.ReceiverId, pMsg.SeqId, msgByte, 3); err != nil {
				deliveryErr = errors.Join(deliveryErr, err)
			}
		}
	}
	return deliveryErr
}

func (i *imDomainImpl) sendGroupMessage(ctx context.Context, userId uint, receiverId uint, seqId string, msgByte []byte, replay int) error {
	if replay < 0 {
		return nil
	}
	// 初次发送才原子入队；重传复用队列项，不重置已收到的 ACK。
	added, err := vars.Redis.Eval(ctx, `
        if redis.call('HEXISTS', KEYS[2], ARGV[1]) == 1 then
            return 0
        end
        redis.call('RPUSH', KEYS[1], ARGV[1])
        redis.call('HSET', KEYS[2], ARGV[1], 'pending')
        redis.call('EXPIRE', KEYS[1], ARGV[2])
        redis.call('EXPIRE', KEYS[2], ARGV[2])
        return 1
    `, []string{redis.GetGroupAckListKey(userId, receiverId), redis.GetGroupAckStatusKey(userId, receiverId)}, seqId, int(time.Hour/time.Second)).Int()
	if err != nil {
		return err
	}
	if added == 0 {
		return nil
	}
	go func() {
		// 后台发送不持有请求的 Gin context，重试次数及生命周期均有限。
		deliveryCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		i.ackListener(deliveryCtx, userId, receiverId, seqId, msgByte, replay)
	}()
	return nil
}

func (i *imDomainImpl) ackListener(ctx context.Context, userId uint, receiverId uint, seqId string, msgByte []byte, replay int) {
	for attempt := 0; attempt <= replay; attempt++ {
		status, err := vars.Redis.HGet(ctx, redis.GetGroupAckStatusKey(userId, receiverId), seqId).Result()
		if err != nil {
			return
		}
		if status == "acknowledged" {
			// ACK 已到但数据库上次失败时，重试游标持久化而不是重复发送。
			err = i.groupAck(ctx, &dto.Ack{SenderId: userId, ReceiverId: receiverId, SeqId: seqId, IsGroup: true})
			if err == nil {
				return
			}
		} else if status == consts.WsMessageAckStatePending {
			err = vars.Ws.SendMessage(userId, msgByte)
		}
		if attempt == replay {
			if err != nil {
				slog.Error("group delivery retries exhausted", "err", err, "seq_id", seqId)
			}
			return
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (i *imDomainImpl) saveOfflineGroupMessage(ctx context.Context, userIdList []uint, seqId string) error {
	offline := &dto.GroupOfflineMessage{
		SeqId: seqId,
	}
	offlineByte, err := json.Marshal(offline)
	if err != nil {
		return err
	}
	message := &dto.Message{
		Cmd:  consts.WsMessageCmdGroupMessage,
		Data: offlineByte,
	}
	messageByte, err := json.Marshal(message)
	if err != nil {
		return err
	}
	for _, id := range userIdList {
		vars.Redis.ZAdd(ctx, redis.GetUserChatKey(id), &redis2.Z{
			Score:  float64(time.Now().Unix()),
			Member: messageByte,
		})
	}
	return nil
}

func (i *imDomainImpl) GetOfflinePrivateMessage(ctx context.Context, userId uint) ([]*dto.Message, error) {
	members, err := vars.Redis.ZRange(ctx, redis.GetUserChatKey(userId), 0, -1).Result()
	if err != nil {
		slog.Error("internal/domain/impl/im_domain_impl.go GetOfflineMessage redis zrange err:", err)
		return nil, err
	}
	messages := make([]*dto.Message, 0, len(members))
	for _, member := range members {
		message := &dto.Message{}
		json.Unmarshal([]byte(member), message)
		messages = append(messages, message)
	}
	return messages, nil
}

func (i *imDomainImpl) GetOfflineGroupMessage(ctx context.Context, groupIds []uint, userId uint) ([]*po.GroupMessage, error) {
	data := make([]*po.GroupMessage, 0)
	for _, id := range groupIds {
		tmp, err := i.imRepo.GetOfflineGroupMessage(ctx, id, userId)
		if err != nil {
			return nil, err
		}
		data = append(data, tmp...)
	}
	return data, nil
}

func (i *imDomainImpl) SendMessage(ctx context.Context, cmd int, receiverId uint, data any) error {
	dataByte, err := json.Marshal(data)
	if err != nil {
		slog.Error("internal/domain/impl/im_domain_impl.go json.Marshal(data) err:", err)
		return err
	}
	msgByte, err := json.Marshal(dto.Message{Cmd: cmd, Data: dataByte})
	if err != nil {
		slog.Error("internal/domain/impl/im_domain_impl.go json.Marshal(msg) err:", err)
		return err
	}
	return vars.Ws.SendMessage(receiverId, msgByte)
}

func (i *imDomainImpl) DeleteOfflinePrivateMessage(ctx context.Context, userId uint, messages []*dto.Message) error {
	if len(messages) == 0 {
		return nil
	}
	members := make([]interface{}, 0, len(messages))
	for _, message := range messages {
		msgByte, _ := json.Marshal(message)
		members = append(members, string(msgByte))
	}
	_, err := vars.Redis.ZRem(ctx, redis.GetUserChatKey(userId), members...).Result()
	if err != nil {
		slog.Error("internal/domain/impl/im_domain_impl.go DeleteOfflineMessage redis zrange err:", err)
		return err
	}

	return nil
}

func (i *imDomainImpl) SaveGroupMessage(ctx context.Context, message *po.GroupMessage) error {
	return i.imRepo.SaveGroupMessage(ctx, message)
}

func (i *imDomainImpl) GetGroupMessageBySeqId(ctx context.Context, seqId string) (*po.GroupMessage, error) {
	return i.imRepo.GetGroupMessageBySeqId(ctx, seqId)
}

func (i *imDomainImpl) HandleOfflineGroupMessage(ctx context.Context, acks []*dto.Ack) error {
	for _, ack := range acks {
		message, err := i.imRepo.GetGroupMessageBySeqId(ctx, ack.SeqId)
		if err != nil {
			return err
		}
		if message.GroupId != ack.ReceiverId {
			return consts.ErrNoPermission
		}
		err = i.imRepo.UpdateGroupMessageLastSeqId(ctx, ack.ReceiverId, ack.SenderId, ack.SeqId)
		if err != nil {
			return err
		}
		listKey := redis.GetGroupAckListKey(ack.SenderId, ack.ReceiverId)
		hashKey := redis.GetGroupAckStatusKey(ack.SenderId, ack.ReceiverId)
		pending, err := vars.Redis.LRange(ctx, listKey, 0, -1).Result()
		if err != nil {
			return err
		}
		confirmed, err := i.imRepo.GetGroupMessageSeqIdsThrough(ctx, ack.ReceiverId, pending, message.ID)
		if err != nil {
			return err
		}
		if len(confirmed) == 0 {
			continue
		}
		arguments := make([]interface{}, len(confirmed))
		for index, seq := range confirmed {
			arguments[index] = seq
		}
		// 只移除数据库确认位置以内的队列项，保留并发到达的新消息和原 TTL。
		if err := vars.Redis.Eval(ctx, `
            local confirmed = {}
            for _, seq in ipairs(ARGV) do
                confirmed[seq] = true
                redis.call('HDEL', KEYS[2], seq)
            end
            local ttl = redis.call('PTTL', KEYS[1])
            local count = redis.call('LLEN', KEYS[1])
            for index = 1, count do
                local seq = redis.call('LPOP', KEYS[1])
                if not confirmed[seq] then
                    redis.call('RPUSH', KEYS[1], seq)
                end
            end
            if ttl >= 0 and redis.call('EXISTS', KEYS[1]) == 1 then
                redis.call('PEXPIRE', KEYS[1], ttl)
            end
            return 1
        `, []string{listKey, hashKey}, arguments...).Err(); err != nil {
			return err
		}
	}
	return nil
}
