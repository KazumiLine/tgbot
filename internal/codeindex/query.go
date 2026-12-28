package codeindex

import (
	"fmt"
	"sort"
	"strings"
	"unicode"
)

// aliasGroups maps COGC domain vocabulary across Traditional Chinese,
// Simplified Chinese and English identifiers. If any member appears in
// the query, all members become search terms.
var aliasGroups = [][]string{
	{"電投手", "电投手", "betting_operator", "betting-operators", "bettingoperator", "betting_operators"},
	{"雲頂", "云顶", "solaire", "yb"},
	{"晨麗", "晨丽", "晨立", "solaire"},
	{"新港", "newport", "np"},
	{"卡卡灣", "卡卡湾", "cagayan"},
	{"帳密", "帐密", "帳號", "帐号", "賬號", "account", "accounts", "operator", "user", "login", "password"},
	{"密碼", "密码", "password"},
	{"開設", "开设", "新增", "建立", "create", "add"},
	{"管理", "manage", "management", "list"},
	{"後台", "后台", "管理後台", "admin", "backoffice"},
	{"路單", "路单", "路圖", "路图", "roadmap", "road"},
	{"限紅", "限红", "limit", "limits"},
	{"代理", "agent", "agents"},
	{"桌台", "桌子", "桌號", "桌号", "table", "tables"},
	{"開牌", "开牌", "settle", "settlement", "round", "deal"},
	{"會員", "会员", "member", "player", "members"},
	{"帳房", "帐房", "butler", "cashier"},
	{"額度", "额度", "credit", "quota"},
	{"權限", "权限", "permission", "permissions", "role", "roles", "rbac"},
	{"角色", "role", "roles"},
	{"子帳號", "子账号", "sub_account", "sub-accounts"},
	{"場館", "场馆", "venue", "venues"},
	{"登入", "登录", "login", "auth"},
	{"注單", "注单", "下注", "bet", "bets"},
	{"報表", "报表", "report", "reports"},
	{"結算", "结算", "settlement", "settle"},
	{"上下分", "transfer", "credit_move"},
	{"錢包", "钱包", "wallet"},
	{"公告", "announcement"},
	{"操作紀錄", "操作记录", "operation_log", "admin_operation_logs"},
}

// simpMap folds common Traditional characters to Simplified so labels in
// the bundled admin UI (Simplified) match Traditional queries.
var simpMap = map[rune]rune{
	'電': '电', '雲': '云', '麗': '丽', '灣': '湾', '帳': '帐', '賬': '帐', '設': '设',
	'後': '后', '圖': '图', '單': '单', '紅': '红', '號': '号', '開': '开', '員': '员',
	'額': '额', '權': '权', '場': '场', '錄': '录', '報': '报', '結': '结', '錢': '钱',
	'碼': '码', '務': '务', '統': '统', '臺': '台', '與': '与', '個': '个', '們': '们',
	'這': '这', '為': '为', '時': '时', '間': '间', '關': '关', '閉': '闭', '啟': '启',
	'動': '动', '態': '态', '異': '异', '確': '确', '認': '认', '請': '请', '審': '审',
	'級': '级', '層': '层', '幣': '币', '種': '种', '類': '类', '區': '区', '塊': '块',
	'線': '线', '網': '网', '頁': '页', '顯': '显', '視': '视', '頻': '频', '轉': '转',
	'換': '换', '選': '选', '擇': '择', '刪': '删', '編': '编', '輯': '辑', '維': '维',
	'護': '护', '運': '运', '營': '营', '際': '际', '國': '国', '華': '华', '語': '语',
	'說': '说', '話': '话', '記': '记', '憶': '忆', '歷': '历', '史': '史', '當': '当',
	'將': '将', '應': '应', '該': '该', '還': '还', '進': '进', '過': '过', '從': '从',
	'來': '来', '對': '对', '於': '于', '無': '无', '沒': '没', '錯': '错', '誤': '误',
	'敗': '败', '勝': '胜', '贏': '赢', '輸': '输', '莊': '庄', '閒': '闲', '龍': '龙',
	'鳳': '凤', '寶': '宝', '戲': '戏', '遊': '游', '廳': '厅', '樓': '楼', '標': '标',
	'籤': '签', '題': '题', '內': '内', '總': '总', '計': '计', '數': '数', '據': '据',
	'庫': '库', '錶': '表', '鐘': '钟', '點': '点', '擊': '击', '鍵': '键', '鎖': '锁',
	'鑰': '钥', '驗': '验', '證': '证', '簽': '签', '發': '发', '佈': '布', '傳': '传',
	'導': '导', '覽': '览', '幫': '帮', '協': '协', '議': '议', '條': '条',
	'則': '则', '規': '规', '範': '范', '圍': '围', '險': '险', '風': '风', '控': '控',
}

func foldSimp(s string) string {
	var b strings.Builder
	for _, r := range s {
		if m, ok := simpMap[r]; ok {
			r = m
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

type term struct {
	text   string
	weight float64
	group  int // alias group index, -1 for raw tokens
}

var stopTokens = map[string]bool{
	"的": true, "在": true, "哪裡": true, "哪里": true, "要": true, "跟": true, "和": true, "是": true,
	"the": true, "where": true, "is": true, "and": true, "a": true, "to": true, "of": true, "in": true,
	"什麼": true, "什么": true, "怎麼": true, "怎么": true, "如何": true, "請問": true, "请问": true,
}

// queryTerms expands a natural-language query into weighted search terms.
func queryTerms(q string) []term {
	fq := foldSimp(q)
	var terms []term
	seen := map[string]bool{}
	add := func(t string, w float64, g int) {
		t = foldSimp(strings.TrimSpace(t))
		if t == "" || seen[t] {
			return
		}
		seen[t] = true
		terms = append(terms, term{t, w, g})
	}
	matchedGroups := 0
	for gi, g := range aliasGroups {
		hit := false
		for _, a := range g {
			fa := foldSimp(a)
			if fa == "" {
				continue
			}
			if isASCII(fa) {
				if containsWord(fq, fa) {
					hit = true
					break
				}
			} else if strings.Contains(fq, fa) {
				hit = true
				break
			}
		}
		if !hit {
			continue
		}
		matchedGroups++
		for _, a := range g {
			w := 3.0
			// Very short ASCII aliases (yb, np) are noisy; down-weight.
			if isASCII(a) && len(a) <= 2 {
				w = 0.8
			}
			add(a, w, gi)
		}
	}
	// Raw tokens: ASCII words and CJK runs.
	for _, tok := range splitTokens(fq) {
		if stopTokens[tok] || len([]rune(tok)) < 2 {
			continue
		}
		add(tok, 2.0, -1)
	}
	_ = matchedGroups
	return terms
}

func isASCII(s string) bool {
	for _, r := range s {
		if r > 127 {
			return false
		}
	}
	return true
}

func containsWord(s, w string) bool {
	idx := 0
	for {
		i := strings.Index(s[idx:], w)
		if i < 0 {
			return false
		}
		i += idx
		before := i == 0 || !isWordByte(s[i-1])
		after := i+len(w) >= len(s) || !isWordByte(s[i+len(w)])
		if before && after {
			return true
		}
		idx = i + 1
	}
}

func isWordByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= '0' && b <= '9'
}

func splitTokens(s string) []string {
	var out []string
	var cur []rune
	curCJK := false
	flush := func() {
		if len(cur) > 0 {
			out = append(out, string(cur))
		}
		cur = nil
	}
	for _, r := range s {
		switch {
		case r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-'):
			if curCJK {
				flush()
			}
			curCJK = false
			cur = append(cur, r)
		case unicode.Is(unicode.Han, r):
			if !curCJK {
				flush()
			}
			curCJK = true
			cur = append(cur, r)
		default:
			flush()
		}
	}
	flush()
	return out
}

type scored struct {
	e     Entry
	score float64
}

// Query returns a compact Markdown report for q. scope optionally limits
// results: routes | ui | tables | symbols (comma separated).
func (idx *Index) Query(q, scope string) string {
	terms := queryTerms(q)
	if len(terms) == 0 {
		return "code_lookup: 查詢沒有可用的關鍵字，請提供功能、頁面、API 或資料表名稱。"
	}
	want := map[Kind]bool{}
	for _, s := range strings.FieldsFunc(strings.ToLower(scope), func(r rune) bool { return r == ',' || r == ' ' || r == '|' }) {
		switch strings.TrimSuffix(s, "s") {
		case "route", "api":
			want[KindRoute] = true
		case "ui", "page", "frontend", "admin":
			want[KindUI] = true
		case "table", "db", "migration":
			want[KindTable] = true
		case "symbol", "go", "handler":
			want[KindSymbol] = true
		}
	}
	// Primary group: the first alias group matched in query order is
	// treated as the subject; reward entries matching it.
	byKind := map[Kind][]scored{}
	for _, e := range idx.Entries {
		if len(want) > 0 && !want[e.Kind] {
			continue
		}
		text := foldSimp(e.text)
		name := foldSimp(e.Name)
		var score float64
		groupsHit := map[int]bool{}
		for _, t := range terms {
			if !strings.Contains(text, t.text) {
				continue
			}
			s := t.weight
			if strings.Contains(name, t.text) {
				s *= 1.6
			}
			score += s
			if t.group >= 0 {
				groupsHit[t.group] = true
			}
		}
		if score == 0 {
			continue
		}
		score += float64(len(groupsHit)) * 1.5
		byKind[e.Kind] = append(byKind[e.Kind], scored{e, score})
	}
	var sb strings.Builder
	head := idx.Head
	if len(head) > 10 {
		head = head[:10]
	}
	if head == "" {
		head = "non-git"
	}
	fmt.Fprintf(&sb, "code_lookup %q — repo %s @ %s（索引 %d 檔 / %d 項）\n", q, idx.Root, head, idx.Files, len(idx.Entries))
	sections := []struct {
		k     Kind
		title string
		limit int
	}{
		{KindRoute, "Routes / APIs", 12},
		{KindUI, "Admin UI / Frontend Pages", 12},
		{KindTable, "DB Tables / Migrations", 8},
		{KindSymbol, "Go Symbols / Handlers", 12},
	}
	total := 0
	for _, sec := range sections {
		list := byKind[sec.k]
		if len(list) == 0 {
			continue
		}
		sort.SliceStable(list, func(i, j int) bool {
			if list[i].score != list[j].score {
				return list[i].score > list[j].score
			}
			if list[i].e.File != list[j].e.File {
				return list[i].e.File < list[j].e.File
			}
			return list[i].e.Line < list[j].e.Line
		})
		// Drop weak tail: keep entries scoring at least 35% of the best.
		best := list[0].score
		fmt.Fprintf(&sb, "\n## %s\n", sec.title)
		n := 0
		for _, s := range list {
			if n >= sec.limit || s.score < best*0.35 {
				break
			}
			loc := fmt.Sprintf("%s:%d", s.e.File, s.e.Line)
			if s.e.Info != "" {
				fmt.Fprintf(&sb, "- %s — %s (%s)\n", s.e.Name, loc, s.e.Info)
			} else {
				fmt.Fprintf(&sb, "- %s — %s\n", s.e.Name, loc)
			}
			n++
			total++
		}
		if len(list) > n {
			fmt.Fprintf(&sb, "- …另有 %d 項較不相關的結果未列出，可用更精確的關鍵字或 scope 縮小\n", len(list)-n)
		}
	}
	if total == 0 {
		sb.WriteString("\n索引中找不到相關項目；可改用 bash grep 搜尋原始碼，或換關鍵字。\n")
	}
	out := sb.String()
	if len(out) > 9000 {
		out = out[:9000] + "\n…[truncated]"
	}
	return out
}
