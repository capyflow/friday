package meeting

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

// 提示词是会议的行为边界：只读、必须给立场、必须给修改项。解析器按这个格式
// 兜底；agent 不照格式写时退回关键词判断，宁可记 abstain 也不假装同意。
const speechFormat = `输出结尾必须包含下面三行（不要省略、不要改标题）：
【立场】同意|反对|弃权
【必须修改】- 一条一行；没有就写「无」
【阻塞】是|否`

// meetingHeader 拼议题与上下文。文件正文直接内联（截断），目录只给路径：
// ACP 没有通用文件附件，目录可见性靠工作区的 additionalDirectories，内置
// Friday 则靠文件工具自己的允许根。
func meetingHeader(mt *Meeting) string {
	var b strings.Builder
	b.WriteString("【会议室】\n")
	b.WriteString("议题：" + mt.Title + "\n")
	if strings.TrimSpace(mt.Brief) != "" {
		b.WriteString("背景：" + strings.TrimSpace(mt.Brief) + "\n")
	}
	var dirs, files []ContextRef
	for _, c := range mt.Context {
		if c.Kind == ContextDir {
			dirs = append(dirs, c)
		} else {
			files = append(files, c)
		}
	}
	if len(dirs) > 0 {
		b.WriteString("上下文目录（只读）：\n")
		for _, c := range dirs {
			b.WriteString("- " + c.Path)
			if c.Note != "" {
				b.WriteString("（" + c.Note + "）")
			}
			b.WriteString("\n")
		}
	}
	if len(files) > 0 {
		b.WriteString("上下文文件：\n")
		for _, c := range files {
			b.WriteString("- " + c.Path)
			if c.Note != "" {
				b.WriteString("（" + c.Note + "）")
			}
			b.WriteString("\n")
			if body, ok := readTextFile(c.Path, 20<<10); ok {
				b.WriteString("```\n" + body + "\n```\n")
			} else {
				b.WriteString("（无法读取正文或不是文本文件，只能按路径自行查看）\n")
			}
		}
	}
	b.WriteString("会议是只读的：不要修改任何文件，不要执行有副作用的命令。\n")
	return b.String()
}

// proposalPrompt 是第一轮第一位发言人的初始方案提示词。
func proposalPrompt(mt *Meeting, p Participant) string {
	return meetingHeader(mt) + fmt.Sprintf(`
你是参会者「%s」（agent：%s）。本轮由你先给出初始方案。
要求：
1. 方案要具体到可执行：目标、步骤、涉及的文件/接口、风险、验收标准。
2. 先给方案，再给立场；不要寒暄，不要复述这条指令。
3. 方案放在【方案】标题下，便于后续轮次修订。

%s`, p.Name, p.Agent, speechFormat)
}

// consolidatePrompt 是后续轮次第一位发言人的合并提示词：把当前方案与未解决
// 修改意见合成一版修订稿，供其他人继续批判。
func consolidatePrompt(mt *Meeting, p Participant, last Speech) string {
	var b strings.Builder
	b.WriteString(meetingHeader(mt))
	b.WriteString(fmt.Sprintf("\n你是参会者「%s」（agent：%s）。本轮由你先做修订：把当前方案与未解决的修改意见合并成一版新方案。\n", p.Name, p.Agent))
	b.WriteString("当前方案：\n" + codeBlock(compact(mt.Draft, 24<<10)) + "\n")
	if len(mt.OpenIssues) > 0 {
		b.WriteString("未解决的修改意见：\n" + bulletList(mt.OpenIssues, 30) + "\n")
	}
	if last.Text != "" {
		b.WriteString("上一位发言（供参考，不要照抄）：\n" + codeBlock(compact(last.Text, 8<<10)) + "\n")
	}
	b.WriteString("要求：直接输出修订后的完整方案，放在【方案】标题下；不要只给 diff。\n")
	b.WriteString(speechFormat)
	return b.String()
}

// critiquePrompt 是普通参会者的批判提示词。
func critiquePrompt(mt *Meeting, p Participant, last Speech) string {
	var b strings.Builder
	b.WriteString(meetingHeader(mt))
	b.WriteString(fmt.Sprintf("\n你是参会者「%s」（agent：%s）。请对当前方案做批判性评价。\n", p.Name, p.Agent))
	if mt.Draft != "" {
		b.WriteString("当前方案：\n" + codeBlock(compact(mt.Draft, 24<<10)) + "\n")
	}
	if last.Text != "" {
		b.WriteString(fmt.Sprintf("上一位发言（%s）：\n%s\n", last.Name, codeBlock(compact(last.Text, 8<<10))))
	}
	if len(mt.OpenIssues) > 0 {
		b.WriteString("未解决的修改意见：\n" + bulletList(mt.OpenIssues, 30) + "\n")
	}
	b.WriteString(`
要求：
1. 至少指出一个具体问题（如果确实没有，说明为什么），不要空泛地说「很好」。
2. 修改意见要可执行：指出哪一段、改成什么、验收标准是什么。
3. 不要重复别人已经提过且没有被反驳的意见；如果同意某条，直接说「同意第 N 条」。
4. 如果方案已经可以交付，明确说「无异议」并给同意立场；不要为了发言而挑刺。

`)
	b.WriteString(speechFormat)
	return b.String()
}

// judgePrompt 是独立裁判的提示词。裁判只看材料、当前方案、各轮发言与未解决
// 异议，不参与讨论。
func judgePrompt(mt *Meeting) string {
	var b strings.Builder
	b.WriteString(meetingHeader(mt))
	b.WriteString("\n你是独立裁判，不参与讨论。请根据下面的材料判断方案是否可交付。\n")
	b.WriteString("当前方案：\n" + codeBlock(compact(mt.Draft, 28<<10)) + "\n")
	if len(mt.OpenIssues) > 0 {
		b.WriteString("未解决的修改意见：\n" + bulletList(mt.OpenIssues, 40) + "\n")
	}
	b.WriteString("各轮发言摘要：\n")
	for _, s := range mt.AllSpeeches() {
		if s.Error != "" {
			continue
		}
		b.WriteString(fmt.Sprintf("- 第%d轮 %s【%s】：%s\n", s.Round, s.Name, stanceLabel(s.Stance),
			compact(oneLine(s.Text), 600)))
		if len(s.MustFix) > 0 {
			b.WriteString("  修改项：" + strings.Join(s.MustFix, "；") + "\n")
		}
	}
	b.WriteString(`
可交付标准：
1. 方案覆盖议题的目标、步骤、风险与验收标准；
2. 没有未解决的阻塞性异议；
3. 方案在当前上下文里可执行，不依赖未确认的假设。

只输出一个 JSON 对象，不要 Markdown 代码围栏，不要额外解释：
{"deliver":true|false,"score":0-100,"mustFix":["..."],"blockingAddressed":["..."],"rationale":"..."}
`)
	return b.String()
}

func stanceLabel(s string) string {
	switch s {
	case "agree":
		return "同意"
	case "object":
		return "反对"
	case "conditional":
		return "有条件同意"
	case "abstain":
		return "弃权"
	default:
		return "未表态"
	}
}

func codeBlock(s string) string {
	return "```\n" + strings.TrimSpace(s) + "\n```"
}

func bulletList(items []string, max int) string {
	var b strings.Builder
	for i, it := range items {
		if i >= max {
			b.WriteString(fmt.Sprintf("- （还有 %d 条未列出）\n", len(items)-max))
			break
		}
		b.WriteString("- " + it + "\n")
	}
	return b.String()
}

func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

// compact 按字节截断，保证不切坏 UTF-8；截断时明确标注。
func compact(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 || len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n…（已截断，原文 %d 字节）", len(s))
}

// readTextFile 读文本文件并截断；二进制 / 读不到 / 体积远超上限都返回 false。
//
// 先 stat 再读：内联进提示词的是"给人看的摘要"，为此把几百 MB 的文件整份读进内存
// 不值当——而且这段每轮、每位参会者拼提示词时都会跑一遍。超上限直接按"太大不内联"
// 处理，让 agent 按路径自己看。
func readTextFile(path string, max int) (string, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	if max > 0 && info.Size() > int64(max)*8 {
		return "", false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return "", false
	}
	return compact(string(data), max), true
}

// parseSpeech 从发言正文里抽立场、修改项与阻塞标记。
func parseSpeech(text string) (stance string, mustFix []string, blocking bool) {
	stance = "unknown"
	hadMarker := false
	if i := strings.Index(text, "【立场】"); i >= 0 {
		hadMarker = true
		line := firstLine(text[i+len("【立场】"):])
		stance = parseStanceWord(line)
	}
	if i := strings.Index(text, "【必须修改】"); i >= 0 {
		rest := text[i+len("【必须修改】"):]
		if j := strings.Index(rest, "【阻塞】"); j >= 0 {
			rest = rest[:j]
		} else if j := strings.Index(rest, "【"); j > 0 {
			rest = rest[:j]
		}
		mustFix = parseBullets(rest)
	}
	if i := strings.Index(text, "【阻塞】"); i >= 0 {
		line := firstLine(text[i+len("【阻塞】"):])
		blocking = strings.Contains(line, "是") && !strings.Contains(line, "否")
	}
	if stance == "unknown" && !hadMarker {
		stance = guessStance(text)
	}
	if blocking && stance != "object" {
		// 只有反对才谈得上阻塞；格式写错时按反对处理，避免把阻塞意见吞掉。
		stance = "object"
	}
	return stance, mustFix, blocking
}

func parseStanceWord(line string) string {
	line = strings.TrimSpace(line)
	// agent 把模板原样抄回来（「同意|反对|弃权」）时不能当成同意：没选就是没表态。
	if strings.Contains(line, "|") {
		return "unknown"
	}
	switch {
	case strings.Contains(line, "不同意"), strings.Contains(line, "反对"):
		return "object"
	case strings.Contains(line, "同意"), strings.Contains(line, "无异议"):
		return "agree"
	case strings.Contains(line, "弃权"), strings.Contains(line, "保留"):
		return "abstain"
	}
	return "unknown"
}

func guessStance(text string) string {
	t := strings.ToLower(text)
	switch {
	case strings.Contains(t, "不可交付"), strings.Contains(t, "不同意"), strings.Contains(t, "反对"),
		strings.Contains(t, "必须修改"), strings.Contains(t, "阻塞"):
		return "object"
	case strings.Contains(t, "无异议"), strings.Contains(t, "同意"), strings.Contains(t, "可以交付"):
		return "agree"
	}
	return "abstain"
}

func parseBullets(block string) []string {
	var out []string
	for _, line := range strings.Split(block, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// 只剥列表标记，不要把「2 个接口」这类正文开头的数字也剥掉。
		if len(line) > 0 && strings.ContainsRune("-*•·", rune(line[0])) {
			line = strings.TrimSpace(line[1:])
		} else if n := leadingListNumber(line); n > 0 {
			line = strings.TrimSpace(line[n:])
		}
		if line == "" || line == "无" || line == "没有" || line == "无。" ||
			strings.Contains(line, "一条一行") {
			continue
		}
		out = append(out, line)
	}
	return out
}

// leadingListNumber 识别「1.」「1、」「1)」「1）」这类编号前缀，返回字节长度。
func leadingListNumber(s string) int {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 || i >= len(s) {
		return 0
	}
	r, size := utf8.DecodeRuneInString(s[i:])
	switch r {
	case '.', '、', ')', '）':
		return i + size
	}
	return 0
}

func firstLine(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		return s[:i]
	}
	return s
}

// extractPlan 取【方案】标题下的正文；没有标题就返回全文（去掉立场段）。
func extractPlan(text string) string {
	body := text
	if i := strings.Index(body, "【方案】"); i >= 0 {
		body = body[i+len("【方案】"):]
	}
	for _, marker := range []string{"【立场】", "【必须修改】", "【阻塞】"} {
		if i := strings.Index(body, marker); i >= 0 {
			body = body[:i]
		}
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return strings.TrimSpace(text)
	}
	return compact(body, 32<<10)
}

// parseVerdict 解析裁判的 JSON；解析失败时退回关键词判断，并保留原文作为理由。
func parseVerdict(text string) Verdict {
	v := Verdict{At: nowFn()}
	raw := strings.TrimSpace(text)
	raw = strings.TrimPrefix(raw, "```json")
	raw = strings.TrimPrefix(raw, "```")
	raw = strings.TrimSuffix(raw, "```")
	start := strings.Index(raw, "{")
	end := strings.LastIndex(raw, "}")
	if start >= 0 && end > start {
		var j struct {
			Deliver           bool     `json:"deliver"`
			Score             int      `json:"score"`
			MustFix           []string `json:"mustFix"`
			BlockingAddressed []string `json:"blockingAddressed"`
			Rationale         string   `json:"rationale"`
		}
		if err := json.Unmarshal([]byte(raw[start:end+1]), &j); err == nil {
			v.Deliver = j.Deliver
			v.Score = j.Score
			v.MustFix = cleanList(j.MustFix)
			v.BlockingAddressed = cleanList(j.BlockingAddressed)
			v.Rationale = strings.TrimSpace(j.Rationale)
			if v.Rationale == "" {
				v.Rationale = strings.TrimSpace(text)
			}
			return v
		}
	}
	v.Deliver = strings.Contains(text, "可交付") && !strings.Contains(text, "不可交付")
	v.Rationale = strings.TrimSpace(text)
	return v
}

func cleanList(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || s == "无" {
			continue
		}
		out = append(out, s)
	}
	return out
}

// nowFn 便于测试固定时间。
var nowFn = func() time.Time { return time.Now() }
