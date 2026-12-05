// inflight.go 是「正在跑的那一轮」的现场落盘：轮次开始即写、跑的过程中续写、
// 轮末删掉。
//
// 为什么需要它：会话投影（acp-threads.json）是**轮末**才写 user/assistant 正文的
// （appendTurnLocked）。轮中途进程退出——内核被杀、服务重启、崩溃——这一轮的正文
// 就一个字都没落盘，重开后那条会话是空的（连「问过什么」都没了），用户看到的是
// 一条凭空出现的空会话；历史上还留下过「有标题、messages 为空」的半截状态。
//
// 为什么单独一个文件而不是直接写主投影：主投影是全量重写（acp-threads.json 已到
// 十几 MB），一轮可能跑几分钟，每 3 秒重写一次全量投影既慢又危险（写一半崩溃就
// 毁掉全部历史）。这里用一个**独立的小文件**只存「当前在跑的那几轮」，写坏了
// 也只影响这些轮次，现场文件与主投影互不牵连。
//
// 生命周期：
//   - 轮次开始：writeInflight 落第一版（用户消息 + 空回答）
//   - 轮次进行中：appendInflightAnswer 续写已产出的回答（跟着回答分段 flush）
//   - 轮次正常结束：clearInflight 删除
//   - 进程启动：restoreInflight 读出残留现场，把这些轮次还原成「已中断」的正文
package acp

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// inflightRecord 是一条「正在跑的那一轮」的现场。
//
// Question/Files 是这一轮用户发的东西；Answer 是到写盘时为止 agent 已经吐出的
// 正文（可能为空：刚发出去还没回字就断了）。At 是最后一次写入时刻。
type inflightRecord struct {
	ThreadID  string    `json:"threadId"`
	TurnID    string    `json:"turnId"`
	Agent     string    `json:"agent"`
	Question  string    `json:"question"`
	Files     []string  `json:"files,omitempty"`
	Answer    string    `json:"answer,omitempty"`
	StartedAt time.Time `json:"startedAt"`
	At        time.Time `json:"at"`
}

// inflightStore 管「进行中轮次」侧车文件的读写。
//
// 写盘用 tmp+rename 原子替换：写一半崩溃不会留下半个 JSON（下次启动读不动就当没有，
// 最多丢这几轮的现场，不会连累主投影）。所有读改写都在同一把锁里做——多条会话
// 可以同时在跑，各自续写自己的现场，不能互相覆盖。
type inflightStore struct {
	mu   sync.Mutex
	path string
}

// newInflightStore 在主投影旁边开一个侧车文件。
// 主投影路径是 acp-threads.json，侧车就叫 acp-inflight.json，同一个数据目录。
func newInflightStore(projectionPath string) *inflightStore {
	return &inflightStore{path: filepath.Join(filepath.Dir(projectionPath), "acp-inflight.json")}
}

// readLocked 读出全部现场。读不动就当没有——现场文件坏了最多丢这几轮的现场。
// 调用方须持 s.mu。
func (s *inflightStore) readLocked() map[string]inflightRecord {
	out := map[string]inflightRecord{}
	data, err := os.ReadFile(s.path)
	if err != nil {
		return out
	}
	var recs []inflightRecord
	if err := json.Unmarshal(data, &recs); err != nil {
		log.Printf("[智能体] 进行中轮次文件损坏（忽略）: %v", err)
		return out
	}
	for _, r := range recs {
		if r.ThreadID != "" {
			out[r.ThreadID] = r
		}
	}
	return out
}

// writeAllLocked 写回全部现场（原子替换）。调用方须持 s.mu。
func (s *inflightStore) writeAllLocked(recs map[string]inflightRecord) {
	list := make([]inflightRecord, 0, len(recs))
	for _, r := range recs {
		list = append(list, r)
	}
	data, err := json.Marshal(list)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		log.Printf("[智能体] 进行中轮次目录创建失败: %v", err)
		return
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		log.Printf("[智能体] 进行中轮次落盘失败: %v", err)
		return
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		log.Printf("[智能体] 进行中轮次落盘失败: %v", err)
	}
}

// put 记一条现场（同一 thread 覆盖上一条：一个 thread 同时只有一轮在跑）。
func (s *inflightStore) put(rec inflightRecord) {
	if s == nil || s.path == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	recs := s.readLocked()
	recs[rec.ThreadID] = rec
	s.writeAllLocked(recs)
}

// appendAnswer 续写某条现场的已产出正文。turnID 对不上（轮末已清、已被新一轮顶替）
// 时不动它——别把上一轮的正文写进新一轮的现场。
func (s *inflightStore) appendAnswer(threadID, turnID, answer string) {
	if s == nil || s.path == "" || answer == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	recs := s.readLocked()
	rec, ok := recs[threadID]
	if !ok || rec.TurnID != turnID {
		return
	}
	rec.Answer = answer
	rec.At = time.Now()
	recs[threadID] = rec
	s.writeAllLocked(recs)
}

// clear 删掉某条会话的现场（轮次结束时调用）。
// 最后一条清掉时把文件整个删掉：空文件只是垃圾，还让「有没有现场」得看内容。
func (s *inflightStore) clear(threadID string) {
	if s == nil || s.path == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	recs := s.readLocked()
	if _, ok := recs[threadID]; !ok {
		return
	}
	delete(recs, threadID)
	if len(recs) == 0 {
		_ = os.Remove(s.path)
		return
	}
	s.writeAllLocked(recs)
}

// read 读出全部现场（进程启动时用）。
func (s *inflightStore) read() map[string]inflightRecord {
	if s == nil || s.path == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readLocked()
}

// writeInflight 记下这一轮刚开始的样子（用户消息 + 空回答）。
func (m *Manager) writeInflight(th *Thread, turnID, question string, files []string) {
	if turnID == "" {
		return
	}
	m.inflight.put(inflightRecord{
		ThreadID:  th.ID,
		TurnID:    turnID,
		Agent:     th.Agent,
		Question:  question,
		Files:     files,
		StartedAt: time.Now(),
		At:        time.Now(),
	})
}

// appendInflightAnswer 续写这一轮已产出的正文（跑的过程中跟着回答分段调用）。
func (m *Manager) appendInflightAnswer(th *Thread, turnID, answer string) {
	m.inflight.appendAnswer(th.ID, turnID, answer)
}

// clearInflight 轮末清掉现场（这一轮已经完整落进投影了）。
func (m *Manager) clearInflight(threadID string) {
	m.inflight.clear(threadID)
}

// restoreInflight 在进程启动时还原「上次跑一半被带走的那一轮」。
//
// 现场里留着这一轮的用户消息与已经吐出的正文。还原成会话正文里的三条：
//   - user：用户当时发的那条
//   - assistant：已经产出的正文（没有正文就说一句「本轮在回答前中断」）
//   - note：说明为什么断在这里
//
// 这样重开那条会话时，看得到「我问过什么、它答到哪」，而不是一片空白。
//
// 已经在主投影里的同一轮不重复还原（轮末正常完成、只是清现场失败时会撞上）。
func (m *Manager) restoreInflight() {
	recs := m.inflight.read()
	if len(recs) == 0 {
		return
	}
	restored := 0
	m.mu.Lock()
	for id, rec := range recs {
		th := m.threads[id]
		if th == nil {
			// 会话已经被删了（删会话时若没清干净）：现场直接丢，别凭空造一条会话。
			continue
		}
		if m.hasInflightTurnLocked(th, rec) {
			// 主投影里已经有这一轮的正文（轮末跑完了，只是清现场没成功）：不重复。
			continue
		}
		th.Messages = append(th.Messages, Entry{
			Role: "user", Text: rec.Question, At: rec.StartedAt,
			Images: len(rec.Files), Files: rec.Files,
		})
		answer := rec.Answer
		if answer == "" {
			answer = "（这一轮在开始回答前就中断了）"
		}
		th.Messages = append(th.Messages, Entry{
			Role: "assistant", Text: answer, At: rec.At, Stopped: "interrupted",
		})
		th.Messages = append(th.Messages, Entry{
			Role: "note", At: rec.At,
			Text: "本轮对话在完成前中断（内核退出或服务重启）：上面的内容是中断前已经发生的部分。",
		})
		if th.Title == "" {
			th.Title = titleFromMessage(rec.Question)
		}
		// 状态一律标成 interrupted：磁盘上这一轮的 state 可能还是 idle/running
		// （轮末没落盘），前端据此挂「上次会话被中断」横幅并提示重接上下文。
		th.State = StateInterrupted
		restored++
	}
	if restored > 0 {
		if err := m.saveLocked(); err != nil {
			log.Printf("[智能体] 中断轮次还原落盘失败: %v", err)
		} else {
			log.Printf("[智能体] 已还原 %d 条被中断的对话", restored)
		}
	}
	m.mu.Unlock()
	// 现场已并进投影，清掉，避免下次启动又还原一遍。
	for id := range recs {
		m.inflight.clear(id)
	}
}

// GetWithInflight 返回单个 thread 的副本；这条会话有「正在跑的那一轮」时，把那一轮
// 的提问补进 messages（回答要等轮末才落投影，这里只补问）。
//
// 为什么需要：另一端发起的轮次，客户端只有两处能得知「问了什么」——事件流的
// user.message，或投影里的 user 条目。两处都有空窗：事件流在 since=0 订阅时会跳过
// 缓冲里的旧事件（客户端在轮次进行中打开会话就正好错过），投影要轮末才落盘。
// 空窗里打开会话，看到的就是「只有回答、没有提问」。在途现场里记着这一轮的提问
// （见 writeInflight），把它补进视图就补上了这个空窗。
//
// 只改这份副本，不动投影：投影的写入时机与内容是既有语义，不能为视图让路。
func (m *Manager) GetWithInflight(id string) (Thread, bool) {
	th, ok := m.Get(id)
	if !ok {
		return Thread{}, false
	}
	rec, ok := m.inflight.read()[id]
	if !ok || (rec.Question == "" && len(rec.Files) == 0) {
		return th, true
	}
	// 投影里已经有这一轮的提问（轮末落盘了、只是现场还没清掉）：不补，免得同一句问两遍。
	// 判据是「时间不早于这一轮开始」——落盘那条的时间是轮末，晚于现场记的开始时刻；
	// 而同一句话以前也问过的话，旧那条的时间更早，不会被误判成「已经有了」。
	for i := len(th.Messages) - 1; i >= 0; i-- {
		e := th.Messages[i]
		if e.Role == "user" && e.Text == rec.Question && !e.At.Before(rec.StartedAt) {
			return th, true
		}
	}
	th.Messages = append(th.Messages, Entry{
		Role: "user", Text: rec.Question, At: rec.StartedAt,
		Images: len(rec.Files), Files: rec.Files,
	})
	return th, true
}

// hasInflightTurnLocked 判断这一轮的内容是不是已经在主投影里了。
// 调用方须持 m.mu。
func (m *Manager) hasInflightTurnLocked(th *Thread, rec inflightRecord) bool {
	for i := len(th.Messages) - 1; i >= 0; i-- {
		e := th.Messages[i]
		if e.Role == "user" && e.Text == rec.Question {
			// user 之后若还有 assistant，说明这一轮已经收尾写过了。
			for j := i + 1; j < len(th.Messages); j++ {
				if th.Messages[j].Role == "assistant" {
					return true
				}
			}
			return false
		}
	}
	return false
}
