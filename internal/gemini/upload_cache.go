package gemini

import (
	"crypto/sha256"
	"sync"
	"time"
)

const (
	// uploadCacheTTL 是账号内附件上传缓存的有效期
	uploadCacheTTL = 25 * time.Minute
	// uploadCacheCap 是每个账号最多缓存的已上传附件数
	uploadCacheCap = 128
)

type cachedUpload struct {
	file    FileData
	expires time.Time
}

// uploadCache 按内容 SHA-256 缓存单个账号最近上传并处理过的附件引用（URL、MIME 与 FileID）
type uploadCache struct {
	mu      sync.Mutex
	entries map[[32]byte]cachedUpload
}

// hashBytes 返回内容的 SHA-256 摘要
func hashBytes(data []byte) [32]byte {
	return sha256.Sum256(data)
}

// uploadCacheKey 按归一后的 MIME 类型、文件名与字节内容生成缓存与去重键，避免同字节不同 MIME 或文件名的附件合并
func uploadCacheKey(file FileData) [32]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(uploadMIME(file.MimeType, file.Data)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(file.FileName))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(file.Data)
	var key [32]byte
	h.Sum(key[:0])
	return key
}

// get 读取未过期的缓存附件，过期条目顺手清除
func (u *uploadCache) get(key [32]byte, now time.Time) (FileData, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.entries == nil {
		return FileData{}, false
	}
	entry, ok := u.entries[key]
	if !ok {
		return FileData{}, false
	}
	if !now.Before(entry.expires) {
		delete(u.entries, key)
		return FileData{}, false
	}
	return entry.file, true
}

// put 写入已上传附件并在达到上限时清理过期与最早过期的条目
func (u *uploadCache) put(key [32]byte, file FileData, now time.Time) {
	if file.URL == "" || file.FileID == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.entries == nil {
		u.entries = make(map[[32]byte]cachedUpload)
	}
	for k, entry := range u.entries {
		if !now.Before(entry.expires) {
			delete(u.entries, k)
		}
	}
	for len(u.entries) >= uploadCacheCap {
		var oldestKey [32]byte
		var oldest time.Time
		first := true
		for k, entry := range u.entries {
			if first || entry.expires.Before(oldest) {
				oldestKey, oldest, first = k, entry.expires, false
			}
		}
		delete(u.entries, oldestKey)
	}
	u.entries[key] = cachedUpload{
		file:    FileData{URL: file.URL, MimeType: file.MimeType, FileID: file.FileID},
		expires: now.Add(uploadCacheTTL),
	}
}

// delete 移除指定摘要的缓存条目（例如上游返回 1100 附件失效时）
func (u *uploadCache) delete(keys [][32]byte) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, key := range keys {
		delete(u.entries, key)
	}
}
