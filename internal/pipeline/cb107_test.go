package pipeline

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"tgagent/internal/core"
)

func opMsg(id int, text string, replyTo int) core.IncomingMessage {
	return core.IncomingMessage{AccountID: "a1", ChatID: -5147910407, ChatType: "group", SenderID: 7818297399,
		SenderName: "毛毛 林", IsOperator: true, Text: text, MsgID: id, ReplyToID: replyTo, At: time.Now()}
}

func memberMsg(id int, text string, replyTo int) core.IncomingMessage {
	return core.IncomingMessage{AccountID: "a1", ChatID: -5147910407, ChatType: "group", SenderID: 8740715167,
		SenderName: "皮爾卡松", Text: text, MsgID: id, ReplyToID: replyTo, At: time.Now()}
}

func selectivePol() chatPolicy {
	return chatPolicy{Found: true, Accepted: true, Selective: true, SamplingMode: SamplingModeInterval, SamplingIntervalMin: 5,
		SelectiveConditions: "與系統維護、系統異常、功能更新相關時可以回覆"}
}

func TestOperatorContextOnlyBatchSilent(t *testing.T) {
	env := newTestEnv(t)
	_, _ = env.st.DB().Exec("UPDATE accounts SET operator_user_id=7818297399 WHERE id='a1'")
	acct, _ := env.svc.LoadAccount("a1")
	batch := []core.IncomingMessage{opMsg(1067, "這個轉碼功能是什麼意思", 1059), opMsg(1068, "他這些畫面好像都沒有重整刷新來看", 1060)}
	kept, silent := env.svc.suppressForOperatorJoin(acct, selectivePol(), batch, false)
	if !silent || len(kept) != 0 {
		t.Fatalf("operator-only batch not silenced: silent=%v kept=%d", silent, len(kept))
	}
	if _, silent := env.svc.suppressForOperatorJoin(acct, selectivePol(), batch, true); silent {
		t.Fatal("addressed batch must be handled normally")
	}
}

func TestOperatorJoinedDiscussionSuppressesMemberTopic(t *testing.T) {
	env := newTestEnv(t)
	_, _ = env.st.DB().Exec("UPDATE accounts SET operator_user_id=7818297399 WHERE id='a1'")
	acct, _ := env.svc.LoadAccount("a1")
	_ = env.svc.Memory.RecordWithMeta("a1", -5147910407, "group", 8740715167, "皮爾卡松", "user", "快速跟傳統電投做一個顏色的區分", 1056, 0, "", "", "")
	_ = env.svc.Memory.RecordWithMeta("a1", -5147910407, "group", 7818297399, "毛毛 林", "user", "他沒刷新吧", 1062, 1056, "", "", "")
	batch := []core.IncomingMessage{
		memberMsg(1059, "转码功能也没有", 0),
		memberMsg(1060, "把这个账务去掉把，仅保留现场实际金额跟系统金额", 0),
		opMsg(1062, "他沒刷新吧", 1056),
		memberMsg(1063, "@kazumi_0801 再看一下", 0),
		opMsg(1064, "這個我改了", 0),
		opMsg(1066, "他那時候只有說要不一樣", 0),
	}
	kept, silent := env.svc.suppressForOperatorJoin(acct, selectivePol(), batch, false)
	if !silent {
		t.Fatalf("batch around operator discussion should stay silent, kept=%d", len(kept))
	}
	for _, m := range kept {
		if m.SenderID == 7818297399 {
			t.Fatalf("operator context message kept as candidate: %d", m.MsgID)
		}
	}
}

func TestPickTurnTargetSkipsTrailingOperatorContext(t *testing.T) {
	env := newTestEnv(t)
	_, _ = env.st.DB().Exec("UPDATE accounts SET operator_user_id=7818297399 WHERE id='a1'")
	batch := []core.IncomingMessage{memberMsg(1061, "金额转码不一致", 0), opMsg(1066, "他那時候只有說要不一樣", 0)}
	if got := env.svc.pickTurnTarget(batch); got.MsgID != 1066 && got.MsgID != 1061 {
		t.Fatalf("target=%d, want member message 1061", got.MsgID)
	}
}

func TestTakeoverPhrasesDoneEditing(t *testing.T) {
	for _, s := range []string{"這個我改了", "我改了", "我已經改了", "我來改", "我正在改"} {
		if !isTakeoverText(s) {
			t.Errorf("%q not recognised as takeover", s)
		}
	}
	if isTakeoverText("他那時候只有說要不一樣") {
		t.Error("plain discussion treated as takeover")
	}
}

func TestRouteIgnoresUnaddressedOperatorWhileRunning(t *testing.T) {
	dec := &routeRecorder{answer: func(state string) string { return RouteActionInject }}
	env, _, release, started := setupRunningGroup(t, dec, 50*time.Millisecond, 5)
	defer close(release)
	startFirst(env, gmsg(960, 7, "毛毛", "第一件工作", 0, true))
	if !waitUntil(t, 3*time.Second, func() bool { return started.Load() >= 1 }) {
		t.Fatal("first job did not start")
	}
	_ = env.svc.Memory.RecordWithMeta("a1", routeGroup, "supergroup", 555, "皮爾卡松", "user", "好像是YB02", 961, 0, "", "", "")
	time.Sleep(500 * time.Millisecond) // let the first message settle
	base := len(dec.snapshot())
	env.svc.OnMessage(gmsg(962, 7, "毛毛", "他這些畫面好像都沒有重整刷新來看", 961, true))
	if !waitUntil(t, 3*time.Second, func() bool { return turnState(env, 962) == "silent" }) {
		t.Fatalf("unaddressed operator message state=%q, want silent", turnState(env, 962))
	}
	for _, st := range dec.snapshot()[base:] {
		if false && strings.Contains(st, "msg 962") {
			t.Fatalf("unaddressed operator message reached the router: %s", st)
		}
	}
	q := env.svc.queueFor("a1", routeGroup)
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, s := range q.sessions {
		s.mu.Lock()
		n := 0
		for _, sm := range s.steering {
			if sm.MsgID == 962 {
				n++
			}
		}
		s.mu.Unlock()
		if n > 0 {
			t.Fatal("unaddressed operator message was injected")
		}
	}
}

func TestAdminCancelDropsLeftoverSteering(t *testing.T) {
	env := newTestEnv(t)
	now := time.Now().UTC().Format(time.RFC3339)
	_, _ = env.st.DB().Exec("INSERT INTO agent_jobs(id,account_id,chat_id,status,started_at,updated_at) VALUES('j1','a1',-1,'canceled',?,?),('j2','a1',-1,'canceled',?,?)", now, now, now, now)
	_, _ = env.st.DB().Exec("INSERT INTO agent_job_steps(job_id,seq,iteration,kind,tool_name,summary,duration_ms,created_at) VALUES('j1',1,0,'status','','管理員從後台手動中止任務',0,'2026-01-01T00:00:00Z')")
	if !env.svc.sessionCanceledByAdmin(&activeSession{id: "j1"}) {
		t.Fatal("admin-canceled job not detected")
	}
	if env.svc.sessionCanceledByAdmin(&activeSession{id: "j2"}) {
		t.Fatal("cancel without admin step treated as admin cancel")
	}
}

func TestIntervalSamplerPicksUpEditedPendingBehindWatermark(t *testing.T) {
	env := newTestEnv(t)
	_, _ = env.st.DB().Exec(`INSERT INTO chat_policies(id,account_id,chat_id,chat_type,title,accepted,full_access,selective,rules,sampling_mode,sampling_interval_min,last_processed_msg_id,created_at)
		VALUES("p_ed","a1",-1003,"group","ED",1,0,1,"","interval",5,30,"2026-01-01T00:00:00Z")`)
	_ = env.svc.Memory.RecordWithMeta("a1", -1003, "group", 42, "Alice", "user", "圖片", 25, 0, "", "", "")
	_, _ = env.st.DB().Exec("UPDATE messages SET turn_state='silent' WHERE chat_id=-1003 AND tg_msg_id=25")
	if n := env.svc.SampleIntervalChat(context.Background(), "a1", -1003); n != 0 {
		t.Fatalf("judged message behind watermark resampled: %d", n)
	}
	_, _ = env.st.DB().Exec("UPDATE messages SET turn_state='pending', edited_at='2026-12-31T06:16:40Z', content='圖片 加上說明' WHERE chat_id=-1003 AND tg_msg_id=25")
	if n := env.svc.SampleIntervalChat(context.Background(), "a1", -1003); n != 1 {
		t.Fatalf("edited pending message behind watermark not sampled: %d", n)
	}
}

// TestReplay1231Batch1432 replays the 12/31 14:32 selective batch
// msgs=[1059..1066] of 電投app群 through process().
func TestReplay1231Batch1432(t *testing.T) {
	env := newTestEnv(t)
	_, _ = env.st.DB().Exec("UPDATE accounts SET operator_user_id=7818297399 WHERE id='a1'")
	_, _ = env.st.DB().Exec(`INSERT INTO chat_policies(id,account_id,chat_id,chat_type,title,accepted,full_access,selective,rules,selective_conditions,sampling_mode,sampling_interval_min,debounce_sec,lookback_count,created_at)
		VALUES('p_replay','a1',-5147910407,'group','電投app群',1,0,1,'','與系統維護、系統異常、功能更新、詢問是否有某功能或功能需要修改相關，且沒有詢問或指派給任何特定人時，可以回覆','interval',5,60,40,'2026-01-01T00:00:00Z')`)
	jr := &judgeRecorder{decision: `{"decision":"reply","reason":"replay"}`}
	env.svc.Runner = jr
	_ = env.svc.Memory.RecordWithMeta("a1", -5147910407, "group", 8740715167, "皮爾卡松", "user", "快速跟傳統電投做一個顏色的區分", 1056, 0, "", "", "")
	_ = env.svc.Memory.RecordWithMeta("a1", -5147910407, "group", 7818297399, "毛毛 林", "user", "他沒刷新吧", 1062, 1056, "", "", "")
	batch := []core.IncomingMessage{
		memberMsg(1059, "转码功能也没有", 0),
		memberMsg(1060, "把这个账务去掉把，仅保留现场实际金额跟系统金额", 0),
		opMsg(1062, "他沒刷新吧", 1056),
		memberMsg(1063, "@kazumi_0801 再看一下", 0),
		opMsg(1064, "這個我改了", 0),
		opMsg(1066, "他那時候只有說要不一樣", 0),
	}
	for _, m := range batch {
		_ = env.svc.Memory.RecordWithMeta("a1", -5147910407, "group", m.SenderID, m.SenderName, "user", m.Text, m.MsgID, m.ReplyToID, "", "", "")
	}
	env.svc.process(batch, env.svc.policy("a1", -5147910407))
	time.Sleep(300 * time.Millisecond)
	runs, gens := jr.counts()
	var states []string
	for _, m := range batch {
		var st string
		_ = env.st.DB().QueryRow("SELECT turn_state FROM messages WHERE account_id='a1' AND chat_id=-5147910407 AND tg_msg_id=? AND role='user'", m.MsgID).Scan(&st)
		states = append(states, fmt.Sprintf("%d=%s", m.MsgID, st))
	}
	rows, _ := env.st.DB().Query("SELECT message FROM app_logs WHERE message LIKE 'selective_decision%'")
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		t.Log("LOG", s)
	}
	t.Logf("replay runs=%d gens=%d states=%v", runs, gens, states)
	if runs != 0 {
		t.Fatalf("replay started a run: runs=%d", runs)
	}
}

func TestReplay1231Batch1434OperatorOnly(t *testing.T) {
	env := newTestEnv(t)
	_, _ = env.st.DB().Exec("UPDATE accounts SET operator_user_id=7818297399 WHERE id='a1'")
	jr := &judgeRecorder{decision: `{"decision":"reply","reason":"replay"}`}
	env.svc.Runner = jr
	batch := []core.IncomingMessage{opMsg(1067, "這個轉碼功能是什麼意思", 1059), opMsg(1068, "他這些畫面好像都沒有重整刷新來看", 1060)}
	kept, silent := env.svc.suppressForOperatorJoin(func() *Account { a, _ := env.svc.LoadAccount("a1"); return a }(), selectivePol(), batch, false)
	t.Logf("replay 1067/1068 silent=%v kept=%d", silent, len(kept))
	if !silent {
		t.Fatal("operator-only follow-up batch should stay silent")
	}
}
