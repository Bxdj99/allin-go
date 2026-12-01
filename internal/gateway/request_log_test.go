package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// 逐请求明细要能记下每次请求的估算积分，且按时间倒序返回。
func TestRequestLogRecordsPerRequestCredit(t *testing.T) {
	resetRequestLog()

	recordRequestLog(RequestLogRow{
		Provider: "workbuddy", Account: "wb-a", Model: "glm-5.3",
		OK: true, In: 1000, Out: 10, EstCredit: 0.0303,
		CacheKnown: true, HitRate: 0.9,
	})
	recordRequestLog(RequestLogRow{
		Provider: "workbuddy", Account: "wb-b", Model: "glm-5.3",
		OK: true, In: 2000, Out: 20, EstCredit: 0.0606,
	})
	recordRequestLog(RequestLogRow{
		Provider: "workbuddy", Account: "wb-a", Model: "glm-5.3",
		OK: false, EstCredit: 0,
	})

	rows := snapshotRequestLog(10)
	if len(rows) != 3 {
		t.Fatalf("应有 3 条，实际 %d", len(rows))
	}
	// 最新一条在最前面
	if rows[0].Account != "wb-a" || rows[0].OK {
		t.Fatalf("首条应是最新的失败请求，实际 %+v", rows[0])
	}
	if rows[1].EstCredit != 0.0606 {
		t.Fatalf("第二条应保留估算积分，实际 %v", rows[1].EstCredit)
	}
	// 序号应递增
	if !(rows[0].Seq > rows[1].Seq && rows[1].Seq > rows[2].Seq) {
		t.Fatalf("序号应递增：%d %d %d", rows[0].Seq, rows[1].Seq, rows[2].Seq)
	}
}

// 环形缓冲满了要覆盖最旧的，不能越界、不能丢最新。
func TestRequestLogRingOverflow(t *testing.T) {
	resetRequestLog()
	for i := 0; i < requestLogCap+50; i++ {
		recordRequestLog(RequestLogRow{
			Account:   "acct",
			In:        i,
			EstCredit: float64(i),
		})
	}
	rows := snapshotRequestLog(requestLogCap * 2)
	if len(rows) != requestLogCap {
		t.Fatalf("封顶应是 %d，实际 %d", requestLogCap, len(rows))
	}
	// 最新一条应是最后写入的
	if rows[0].In != requestLogCap+49 {
		t.Fatalf("最新一条应是 %d，实际 %d", requestLogCap+49, rows[0].In)
	}
	// 最旧一条应是第 50 次写入的（前 50 条被覆盖）
	if rows[len(rows)-1].In != 50 {
		t.Fatalf("最旧一条应是 50，实际 %d", rows[len(rows)-1].In)
	}
}

// 接口要能返回明细与窗口合计。
func TestRequestLogAPI(t *testing.T) {
	resetRequestLog()
	recordRequestLog(RequestLogRow{Account: "a", In: 1000, Out: 10, EstCredit: 0.0303, OK: true})
	recordRequestLog(RequestLogRow{Account: "b", In: 2000, Out: 20, EstCredit: 0.0606, OK: true})

	s := &Server{}
	req := httptest.NewRequest(http.MethodGet, "/api/usage/requests?limit=10", nil)
	w := httptest.NewRecorder()
	s.handleRequestLog(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d", w.Code)
	}
	var got struct {
		OK     bool            `json:"ok"`
		Count  int             `json:"count"`
		Rows   []RequestLogRow `json:"rows"`
		SumEst float64         `json:"sumEst"`
		SumIn  int             `json:"sumIn"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if !got.OK || got.Count != 2 {
		t.Fatalf("期望 ok/count=2，实际 %v/%d", got.OK, got.Count)
	}
	if got.SumIn != 3000 {
		t.Fatalf("合计输入应为 3000，实际 %d", got.SumIn)
	}
	if got.SumEst < 0.0908 || got.SumEst > 0.0910 {
		t.Fatalf("合计估算应约 0.0909，实际 %v", got.SumEst)
	}
}

// 只接受 GET。
func TestRequestLogMethodGuard(t *testing.T) {
	s := &Server{}
	req := httptest.NewRequest(http.MethodPost, "/api/usage/requests", nil)
	w := httptest.NewRecorder()
	s.handleRequestLog(w, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("期望 405，实际 %d", w.Code)
	}
}
