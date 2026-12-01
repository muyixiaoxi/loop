package impl

import (
	"context"
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"loop_server/internal/model/po"
)

func TestGroupCursorCannotRegressOrCrossGroups(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	if err := db.AutoMigrate(&po.GroupMessage{}, &po.GroupShip{}); err != nil {
		t.Fatal(err)
	}
	messages := []po.GroupMessage{{Model: gorm.Model{ID: 1}, GroupId: 10, SenderId: 1, SeqId: "first"}, {Model: gorm.Model{ID: 2}, GroupId: 10, SenderId: 1, SeqId: "second"}, {Model: gorm.Model{ID: 3}, GroupId: 20, SenderId: 1, SeqId: "other"}}
	if err := db.Create(&messages).Error; err != nil {
		t.Fatal(err)
	}
	ships := []po.GroupShip{{GroupId: 10, UserId: 2, Role: 1}, {GroupId: 10, UserId: 3, Role: 1}, {GroupId: 20, UserId: 2, Role: 1}}
	if err := db.Create(&ships).Error; err != nil {
		t.Fatal(err)
	}
	repo := NewImRepoImpl(db)
	ctx := context.Background()
	if err := repo.UpdateGroupMessageLastSeqId(ctx, 10, 2, "second"); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpdateGroupMessageLastSeqId(ctx, 10, 2, "first"); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpdateGroupMessageLastSeqId(ctx, 10, 2, "other"); err == nil {
		t.Fatal("cross-group cursor was accepted")
	}
	var all []po.GroupShip
	if err := db.Order("id").Find(&all).Error; err != nil {
		t.Fatal(err)
	}
	if all[0].LastAckSeqId != "second" || all[1].LastAckSeqId != "" || all[2].LastAckSeqId != "" {
		t.Fatalf("unexpected cursors: %+v", all)
	}
	if err := repo.UpdateGroupMessageLastSeqId(ctx, 10, 2, "missing"); err == nil {
		t.Fatal("unknown cursor was accepted")
	}
}
