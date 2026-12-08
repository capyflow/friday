package acp

import (
	"context"
	"sync"
	"time"

	"github.com/capyflow/friday/internal/eventbus"
)

const (
	// queueMax 是每个会话的排队上限：再多就别排了，让用户先等前面的跑完。
	queueMax = 20
	// queueTTL 是排队项的最长等待：超过十分钟还没轮到就丢掉——半小时前
	// 问的一句话突然开跑，对谁都是惊吓。
	queueTTL = 10 * time.Minute
)

// queuedTurn 是排队中的一轮。
type queuedTurn struct {
	// id 是 turnId：入队时就分配，真正开跑时还是它。旧实现里排队没有服务端
	// id，前端重发时另拿一个，两端对不上号——双端同步要的就是同一个 id。
	id string
	// text 是这一轮的问题文本。
	text string
	// imgs 是随消息带的图片。
	imgs []Image
	// origin 是发起端标识（谁排的、哪台设备）。
	origin eventbus.Origin
	// enqueuedAt 是入队时刻（超时判定用）。
	enqueuedAt time.Time
	// ctx 是提交时的请求上下文：只留取值（trace id），取消信号早被摘掉
	// （关页面不中止这一轮，见 manager.go Send 的说明）。
	ctx context.Context
	// announced 为真表示提问已经广播过了（user.message）：立即开跑的那一轮在
	// 提交时就广播了，排队的那一轮等到真开跑时才广播——别广播两次。
	announced bool
}

// queuedTurnView 是排队项的对外视图：前端据此画排队条。
type queuedTurnView struct {
	TurnID string `json:"turnId"`
	Text   string `json:"text"`
	Images int    `json:"images,omitempty"`
	// ImageIDs 是随这条排队的图片上传 id（「取回编辑」要用它把图放回输入区）。
	ImageIDs []string `json:"imageIds,omitempty"`
	Position int      `json:"position"`
	Device   string   `json:"device,omitempty"`
}

// turnQueue 是单个会话的 FIFO 队列。
//
// 为什么在服务端：以前队列在各客户端的内存里（WorkspaceView 的 enqueue/
// pumpQueue），手机端排的队桌面端看不见也管不了，两套队列各放各的，谁先提交
// 谁先跑。收进内核后两端看到的是同一条队列、同一份位次，发起端关掉页面也不
// 影响排队项继续跑。
type turnQueue struct {
	mu    sync.Mutex
	items []*queuedTurn
	// paused 为真时执行器停在这里：队首不取，等继续。
	paused bool
}

// push 入队并返回位次（1 起）。
func (q *turnQueue) push(t *queuedTurn) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.items = append(q.items, t)
	return len(q.items)
}

// pop 取走队首；队列空返回 nil。
func (q *turnQueue) pop() *queuedTurn {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return nil
	}
	t := q.items[0]
	q.items = q.items[1:]
	return t
}

// peek 看队首但不取（超时判定用）。
func (q *turnQueue) peek() *queuedTurn {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return nil
	}
	return q.items[0]
}

// len 队列长度。
func (q *turnQueue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// remove 按 turnId 撤掉某一项（已经开跑的撤不掉，返回 nil）。
func (q *turnQueue) remove(id string) *queuedTurn {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i, t := range q.items {
		if t.id == id {
			q.items = append(q.items[:i], q.items[i+1:]...)
			return t
		}
	}
	return nil
}

// moveTo 把 id 那项挪到第 pos 位（1 起，1 = 队首），其余项的位次顺延。
//
// 找不到（已经开跑了）返回 nil：调用方要如实告诉用户"挪不动了"，不能假装
// 挪成功——前端会按服务端给的位次重画队列。
func (q *turnQueue) moveTo(id string, pos int) *queuedTurn {
	q.mu.Lock()
	defer q.mu.Unlock()
	idx := -1
	for i, t := range q.items {
		if t.id == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil
	}
	t := q.items[idx]
	// 先摘出来再插：目标位次按"摘掉它之后"的序列算（pos=1 即队首）。
	rest := make([]*queuedTurn, 0, len(q.items)-1)
	rest = append(rest, q.items[:idx]...)
	rest = append(rest, q.items[idx+1:]...)
	if pos < 1 {
		pos = 1
	}
	if pos > len(rest)+1 {
		pos = len(rest) + 1
	}
	q.items = append(q.items[:0], rest[:pos-1]...)
	q.items = append(q.items, t)
	q.items = append(q.items, rest[pos-1:]...)
	return t
}

// editText 改排队项的文字：turnId、位次与图片都不动，只换内容。
//
// 为什么文本存在服务端：队列在服务端，编辑就也得在服务端改——只改前端那份
// 的话，另一端看到的还是旧内容，两端就对不上了。
func (q *turnQueue) editText(id, text string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, t := range q.items {
		if t.id == id {
			t.text = text
			return true
		}
	}
	return false
}

// snapshot 返回排队项快照（位次从 1 起，与入队时的位次一致）。
func (q *turnQueue) snapshot() []queuedTurnView {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]queuedTurnView, 0, len(q.items))
	for i, t := range q.items {
		ids := make([]string, 0, len(t.imgs))
		for _, im := range t.imgs {
			if im.ID != "" {
				ids = append(ids, im.ID)
			}
		}
		out = append(out, queuedTurnView{
			TurnID: t.id, Text: t.text, Images: len(t.imgs), ImageIDs: ids,
			Position: i + 1, Device: t.origin.Device,
		})
	}
	return out
}

// setPaused 暂停/继续队列，返回新状态。
func (q *turnQueue) setPaused(p bool) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.paused = p
	return q.paused
}

// isPaused 队列是否处于暂停状态。
func (q *turnQueue) isPaused() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.paused
}
