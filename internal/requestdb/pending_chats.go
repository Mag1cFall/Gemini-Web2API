package requestdb

import (
	"context"
)

// PendingChat 是一个待从账号网页历史删除的会话及删除时所用的模型模式、变体键与思考强度
type PendingChat struct {
	CID     string
	Account string
	Mode    int
	Variant string
	Level   int
}

// SavePendingChat 写入或替换待删除会话，返回时已落盘
func (store *Store) SavePendingChat(ctx context.Context, chat PendingChat) error {
	_, err := store.db.ExecContext(ctx, `INSERT INTO pending_chats(cid,account,mode,variant,level) VALUES(?,?,?,?,?)
ON CONFLICT(cid) DO UPDATE SET account=excluded.account, mode=excluded.mode, variant=excluded.variant, level=excluded.level`,
		chat.CID, chat.Account, chat.Mode, chat.Variant, chat.Level)
	return err
}

// RemovePendingChat 删除已从网页历史删除的会话记录
func (store *Store) RemovePendingChat(ctx context.Context, cid string) error {
	_, err := store.db.ExecContext(ctx, `DELETE FROM pending_chats WHERE cid=?`, cid)
	return err
}

// PendingChats 返回上次运行留下的全部待删除会话
func (store *Store) PendingChats(ctx context.Context) ([]PendingChat, error) {
	rows, err := store.reads.QueryContext(ctx, `SELECT cid,account,mode,variant,level FROM pending_chats`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var chats []PendingChat
	for rows.Next() {
		var chat PendingChat
		if err := rows.Scan(&chat.CID, &chat.Account, &chat.Mode, &chat.Variant, &chat.Level); err != nil {
			return nil, err
		}
		chats = append(chats, chat)
	}
	return chats, rows.Err()
}
