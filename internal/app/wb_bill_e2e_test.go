package app

// WorkBuddy 计费测试：签到幂等语义、个人资源包聚合、企业积分、handler 分流
//（国内/国际/企业）、余额快照落盘与自动签到时点计算。

import (
	"encoding/json"
	"fmt"
	"io"
	"llmrouter/internal/upstream/workbuddy"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// wbBillingUpstream 起一个带计费端点的伪造上游：checkin 控制签到行为，personal /
// enterprise 分别是两个余额端点的响应；返回各端点命中计数。

func wbBillingUpstream(t *testing.T, checkin func(w http.ResponseWriter), personal, enterprise string) (*httptest.Server, *map[string]*atomic.Int32) {
	t.Helper()
	hits := map[string]*atomic.Int32{
		"daily-checkin": {}, "get-user-resource": {}, "get-enterprise-user-usage": {}, "refresh": {},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v2/billing/meter/daily-checkin", func(w http.ResponseWriter, r *http.Request) {
		hits["daily-checkin"].Add(1)
		checkin(w)
	})
	mux.HandleFunc("POST /v2/plugin/auth/token/refresh", func(w http.ResponseWriter, r *http.Request) {
		hits["refresh"].Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"data":{"accessToken":"at-new","refreshToken":"rt-new","expiresIn":3600}}`)
	})
	mux.HandleFunc("POST /v2/billing/meter/get-user-resource", func(w http.ResponseWriter, r *http.Request) {
		hits["get-user-resource"].Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, personal)
	})
	mux.HandleFunc("POST /v2/billing/meter/get-enterprise-user-usage", func(w http.ResponseWriter, r *http.Request) {
		hits["get-enterprise-user-usage"].Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, enterprise)
	})
	up := httptest.NewServer(mux)
	t.Cleanup(up.Close)
	return up, &hits
}

func TestWBCheckinSemantics(t *testing.T) {
	ok := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"data":{}}`)
	}
	already := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		fmt.Fprint(w, `{"code":10001,"msg":"今天已签到，请明天再来"}`)
	}
	rejected := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		fmt.Fprint(w, `{"code":10001,"msg":"企业账号不支持该操作"}`)
	}
	for name, tc := range map[string]struct {
		checkin     func(w http.ResponseWriter)
		wantAlready bool
		wantErr     string
	}{
		"签到成功":      {ok, false, ""},
		"当天已签过幂等":   {already, true, ""},
		"真实失败按错误返回": {rejected, false, "企业账号不支持该操作"},
	} {
		t.Run(name, func(t *testing.T) {
			up, _ := wbBillingUpstream(t, tc.checkin, `{"code":0,"data":{}}`, `{"code":0,"data":{}}`)
			s, _ := newTestServer(t)
			p, _ := addWBProviderModel(t, s, up.URL, "glm-5.0", &WorkBuddyCred{UID: "u", AccessToken: "at-1"})
			got, err := s.wbAdapter().Checkin(*p)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("应报错含 %q: %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("不应报错: %v", err)
			}
			if got == nil || got.Already != tc.wantAlready {
				t.Fatalf("already = %v, want %v（err=%v）", got, tc.wantAlready, err)
			}
		})
	}
}

// HTTP 层 500 但信封里没业务码（或不是 JSON）时不能当成功吞掉

func TestWBCheckinBareHTTPErrorIsFailure(t *testing.T) {
	for name, body := range map[string]string{
		"JSON 缺 code": `{"message":"upstream panic"}`,
		"HTML 风控页":    `<html><body>blocked</body></html>`,
	} {
		t.Run(name, func(t *testing.T) {
			up, _ := wbBillingUpstream(t, func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(500)
				fmt.Fprint(w, body)
			}, `{"code":0,"data":{}}`, `{"code":0,"data":{}}`)
			s, _ := newTestServer(t)
			p, _ := addWBProviderModel(t, s, up.URL, "glm-5.0", &WorkBuddyCred{UID: "u", AccessToken: "at-1"})
			res, err := s.wbAdapter().Checkin(*p)
			if err == nil || (res != nil && res.Already) {
				t.Fatalf("HTTP 500 应报错: res=%+v err=%v", res, err)
			}
			if !strings.Contains(err.Error(), "HTTP 500") {
				t.Fatalf("错误应带状态码: %v", err)
			}
			if st, _ := s.store.Provider(p.ID); st.WB.LastCheckinDay != "" {
				t.Fatalf("失败不应记录签到日期，得到 %q", st.WB.LastCheckinDay)
			}
		})
	}
}

// 当天已签过（手动签过或重启后重跑）不再请求签到接口，只刷新余额快照

func TestWBCheckinRoundSkipsSameDayRepeat(t *testing.T) {
	up, hits := wbBillingUpstream(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"data":{}}`)
	}, `{"code":0,"data":{}}`, `{"code":0,"data":{}}`)
	s, _ := newTestServer(t)
	p, _ := addWBProviderModel(t, s, up.URL, "glm-5.0", &WorkBuddyCred{UID: "u", AccessToken: "at-1"})
	now := time.Now()
	s.wbAdapter().CheckinRound(now)
	s.wbAdapter().CheckinRound(now) // 同日重跑：已签过，只刷余额
	if got := (*hits)["daily-checkin"].Load(); got != 1 {
		t.Fatalf("当天应只签到一次，实际 %d 次", got)
	}
	if got := (*hits)["get-user-resource"].Load(); got != 2 {
		t.Fatalf("每轮都应刷新余额，实际 %d 次", got)
	}
	if st, _ := s.store.Provider(p.ID); st.WB.LastCheckinDay != workbuddy.CheckinDay(now) {
		t.Fatalf("签到日期应按北京时间落盘，得到 %q", st.WB.LastCheckinDay)
	}
}

// 首次签到失败后一分钟只重试一次；再失败即结束，不连环重试

func TestWBCheckinRoundRetriesOnceAfterFailure(t *testing.T) {
	old := workbuddy.CheckinRetryDelay
	workbuddy.CheckinRetryDelay = 0 // 测试不等一分钟
	t.Cleanup(func() { workbuddy.CheckinRetryDelay = old })

	up, hits := wbBillingUpstream(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		fmt.Fprint(w, `{"code":10001,"msg":"企业账号不支持该操作"}`)
	}, `{"code":0,"data":{}}`, `{"code":0,"data":{}}`)
	s, _ := newTestServer(t)
	p, _ := addWBProviderModel(t, s, up.URL, "glm-5.0", &WorkBuddyCred{UID: "u", AccessToken: "at-1"})
	now := time.Now()
	s.wbAdapter().CheckinRound(now)
	if got := (*hits)["daily-checkin"].Load(); got != 2 {
		t.Fatalf("失败后应重试一次（共 2 次请求），实际 %d 次", got)
	}
	if st, _ := s.store.Provider(p.ID); st.WB.LastCheckinDay != "" {
		t.Fatalf("失败不应记录签到日期，得到 %q", st.WB.LastCheckinDay)
	}
}

// 首次失败、一分钟后重试成功：记为当天已签，同日不再请求签到接口

func TestWBCheckinRoundRetrySucceeds(t *testing.T) {
	old := workbuddy.CheckinRetryDelay
	workbuddy.CheckinRetryDelay = 0
	t.Cleanup(func() { workbuddy.CheckinRetryDelay = old })

	var calls atomic.Int32
	up, hits := wbBillingUpstream(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) == 1 {
			w.WriteHeader(500)
			fmt.Fprint(w, `{"code":10001,"msg":"服务繁忙"}`)
			return
		}
		fmt.Fprint(w, `{"code":0,"data":{}}`)
	}, `{"code":0,"data":{}}`, `{"code":0,"data":{}}`)
	s, _ := newTestServer(t)
	p, _ := addWBProviderModel(t, s, up.URL, "glm-5.0", &WorkBuddyCred{UID: "u", AccessToken: "at-1"})
	now := time.Now()
	s.wbAdapter().CheckinRound(now)
	if got := (*hits)["daily-checkin"].Load(); got != 2 {
		t.Fatalf("首次 500 后应重试成功（共 2 次），实际 %d 次", got)
	}
	if st, _ := s.store.Provider(p.ID); st.WB.LastCheckinDay != workbuddy.CheckinDay(now) {
		t.Fatalf("重试成功应记录签到日期，得到 %q", st.WB.LastCheckinDay)
	}
	s.wbAdapter().CheckinRound(now) // 同日再跑：已签过，不再请求签到
	if got := (*hits)["daily-checkin"].Load(); got != 2 {
		t.Fatalf("重试成功当天不应再签到，实际 %d 次", got)
	}
}

// 签到遇 401/12153 时强制续期一次并重试（走手动签到同一条 checkin 路径）

func TestWBCheckinRefreshExpiredTokenAndRetries(t *testing.T) {
	var calls atomic.Int32
	up, hits := wbBillingUpstream(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) == 1 {
			w.WriteHeader(401)
			fmt.Fprint(w, `{"code":12153,"msg":"token expired"}`)
			return
		}
		fmt.Fprint(w, `{"code":0,"data":{}}`)
	}, `{"code":0,"data":{}}`, `{"code":0,"data":{}}`)
	s, _ := newTestServer(t)
	p, _ := addWBProviderModel(t, s, up.URL, "glm-5.0", &WorkBuddyCred{
		UID: "u", AccessToken: "at-old", RefreshToken: "rt-old",
		ExpiresAt: workbuddy.TimePtr(time.Now().Add(time.Hour)),
	})
	res, err := s.wbAdapter().Checkin(*p)
	if err != nil || res == nil || res.Already {
		t.Fatalf("续期重试后应签到成功: res=%+v err=%v", res, err)
	}
	if got := (*hits)["refresh"].Load(); got != 1 {
		t.Fatalf("凭证失效应强制续期一次，实际 %d 次", got)
	}
	if got := (*hits)["daily-checkin"].Load(); got != 2 {
		t.Fatalf("续期后应重试签到（共 2 次），实际 %d 次", got)
	}
	if st, _ := s.store.Provider(p.ID); st.WB == nil || st.WB.AccessToken != "at-new" {
		t.Fatalf("续期结果应回写凭证: %#v", st.WB)
	}
}

// 上游回「今天已签到」（如官方客户端已签）同样算当天已签，同日重跑不再请求

func TestWBCheckinRoundHonorsUpstreamAlready(t *testing.T) {
	up, hits := wbBillingUpstream(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		fmt.Fprint(w, `{"code":10001,"msg":"今天已签到，请明天再来"}`)
	}, `{"code":0,"data":{}}`, `{"code":0,"data":{}}`)
	s, _ := newTestServer(t)
	addWBProviderModel(t, s, up.URL, "glm-5.0", &WorkBuddyCred{UID: "u", AccessToken: "at-1"})
	now := time.Now()
	s.wbAdapter().CheckinRound(now)
	s.wbAdapter().CheckinRound(now)
	if got := (*hits)["daily-checkin"].Load(); got != 1 {
		t.Fatalf("上游幂等命中后当天不应再请求签到，实际 %d 次", got)
	}
}

func TestWBPersonalUsageAggregation(t *testing.T) {
	// 周期口径优先、缺周期回退总剩余、负值截零、缺总额不凑 total（对齐 ccLoad 实测口径）
	mixed := `{"code":0,"data":{"Response":{"Data":{"Accounts":[
		{"CycleCapacitySize":2000,"CycleCapacityRemain":1200,"CycleCapacityUsed":800,"CapacityRemain":9999},
		{"CycleCapacitySize":0,"CycleCapacityRemain":300,"CycleCapacityUsed":700,"CapacityRemain":9999},
		{"CycleCapacitySize":0,"CycleCapacityRemain":0,"CycleCapacityUsed":0,"CapacityRemain":100},
		{"CycleCapacitySize":100,"CycleCapacityRemain":-1,"CycleCapacityUsed":101,"CapacityRemain":500}
	]}}}}`
	up, _ := wbBillingUpstream(t, func(w http.ResponseWriter) {}, mixed, `{"code":0,"data":{}}`)
	s, _ := newTestServer(t)
	p, _ := addWBProviderModel(t, s, up.URL, "glm-5.0", &WorkBuddyCred{UID: "u", AccessToken: "at-1"})
	u, err := s.wbAdapter().UserResource(*p)
	if err != nil {
		t.Fatal(err)
	}
	if u.Remain != 1600 || u.Total != nil || u.Used != nil {
		t.Fatalf("混合套餐聚合 = remain %v total %v used %v, want 1600 / nil / nil", u.Remain, u.Total, u.Used)
	}

	complete := `{"code":0,"data":{"Response":{"Data":{"Accounts":[
		{"CycleCapacitySize":500,"CycleCapacityRemain":484.5,"CapacitySize":9999},
		{"CapacitySize":1500,"CapacityRemain":1400}
	]}}}}`
	up2, _ := wbBillingUpstream(t, func(w http.ResponseWriter) {}, complete, `{"code":0,"data":{}}`)
	p2, _ := addWBProviderModel(t, s, up2.URL, "glm-5.0", &WorkBuddyCred{UID: "u2", AccessToken: "at-1"})
	u2, err := s.wbAdapter().UserResource(*p2)
	if err != nil {
		t.Fatal(err)
	}
	if u2.Remain != 1884.5 || u2.Total == nil || *u2.Total != 2000 || u2.Used == nil || *u2.Used != 115.5 {
		t.Fatalf("完整套餐聚合 = %+v, want remain 1884.5 total 2000 used 115.5", u2)
	}
}

func TestWBEnterpriseUsage(t *testing.T) {
	for name, tc := range map[string]struct {
		body    string
		remain  float64
		unlimit bool
		wantErr bool
	}{
		"有限额度保留小数": {`{"code":0,"data":{"credit":104.35,"limitNum":2000}}`, 1895.65, false, false},
		"用尽截零":     {`{"code":0,"data":{"credit":2001.5,"limitNum":2000}}`, 0, false, false},
		"无限额度":     {`{"code":0,"data":{"credit":123.45,"limitNum":-1}}`, 0, true, false},
		"缺字段报错":    {`{"code":0,"data":{"limitNum":2000}}`, 0, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			up, _ := wbBillingUpstream(t, func(w http.ResponseWriter) {}, `{"code":0,"data":{}}`, tc.body)
			s, _ := newTestServer(t)
			p, _ := addWBProviderModel(t, s, up.URL, "glm-5.0",
				&WorkBuddyCred{UID: "u", AccessToken: "at-1", EnterpriseID: "ent-1"})
			u, err := s.wbAdapter().UserResource(*p)
			if tc.wantErr {
				if err == nil {
					t.Fatal("应报错")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if u.Unlimited != tc.unlimit || u.Remain != tc.remain {
				t.Fatalf("企业积分 = %+v, want remain %v unlimited %v", u, tc.remain, tc.unlimit)
			}
			if !tc.unlimit && (u.Total == nil || *u.Total != 2000 || u.Used == nil) {
				t.Fatalf("有限额度应带 total/used: %+v", u)
			}
		})
	}
}

func TestWBCheckinHandlerRouting(t *testing.T) {
	var checkinBody, resourceBody, statusBody map[string]any
	var checkinHdr, statusHdr http.Header
	up, hits := wbBillingUpstream(t, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"data":{"credit":25}}`)
	}, `{"code":0,"data":{"Response":{"Data":{"Accounts":[{"CapacitySize":2000,"CapacityRemain":1600}]}}}}`,
		`{"code":0,"data":{"credit":10,"limitNum":2000}}`)
	mux := up.Config.Handler.(*http.ServeMux) // 包一层捕获请求形状后转给计费 mux
	up2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/billing/meter/checkin-activity-status":
			b, _ := io.ReadAll(r.Body)
			json.Unmarshal(b, &statusBody)
			statusHdr = r.Header.Clone()
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"code":0,"data":{"active":true,"today_checked_in":false,"daily_credit":25}}`)
			return
		case "/v2/billing/meter/daily-checkin":
			b, _ := io.ReadAll(r.Body)
			json.Unmarshal(b, &checkinBody)
			checkinHdr = r.Header.Clone()
		case "/v2/billing/meter/get-user-resource":
			b, _ := io.ReadAll(r.Body)
			json.Unmarshal(b, &resourceBody)
		}
		mux.ServeHTTP(w, r)
	}))
	defer up2.Close()
	s, app := newTestServer(t)
	p, _ := addWBProviderModel(t, s, up2.URL, "glm-5.0", &WorkBuddyCred{UID: "uid-9", AccessToken: "at-1"})

	// 个人国内版：签到 + 刷新余额，快照落盘
	resp, body := postJSON(t, app, "/api/providers/"+p.ID+"/wb-checkin", `{}`)
	if resp.StatusCode != 200 {
		t.Fatalf("签到应成功: %d %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, `"already_checked_in":false`) || !strings.Contains(body, `"remain":1600`) {
		t.Fatalf("签到响应应含幂等标记与余额: %s", body)
	}
	if (*hits)["daily-checkin"].Load() != 1 || (*hits)["get-user-resource"].Load() != 1 {
		t.Fatal("个人国内版应各调一次签到与余额接口")
	}
	if len(checkinBody) != 0 {
		t.Fatalf("签到体应为空 JSON: %v", checkinBody)
	}
	if checkinHdr.Get("Authorization") != "Bearer at-1" || checkinHdr.Get("X-User-Id") != "uid-9" || checkinHdr.Get("X-Refresh-Token") != "" {
		t.Fatalf("计费请求头不对: %v", checkinHdr)
	}
	// 计费请求也要带官方客户端来源指纹，否则容易被上游风控当成脚本
	if checkinHdr.Get("User-Agent") != workbuddy.CLIUserAgent() ||
		checkinHdr.Get("Origin") != "https://www.codebuddy.cn" ||
		checkinHdr.Get("Referer") != "https://www.codebuddy.cn/" ||
		checkinHdr.Get("X-Requested-With") != "XMLHttpRequest" ||
		checkinHdr.Get("X-CodeBuddy-Request") != "1" {
		t.Fatalf("计费请求应带官方客户端指纹: %v", checkinHdr)
	}
	if resourceBody["ProductCode"] != "p_tcaca" || resourceBody["PageNumber"] != float64(1) || resourceBody["PageSize"] != float64(100) {
		t.Fatalf("余额请求筛选条件不对: %v", resourceBody)
	}
	if st, _ := s.store.Provider(p.ID); st.WB == nil || st.WB.Usage == nil || st.WB.Usage.Remain != 1600 {
		t.Fatalf("余额快照应写入凭证: %#v", st.WB)
	}

	// 国际版（WorkBuddy AI）：两步签到（先活动状态再提交）+ 刷新余额，桌面 Electron UA
	pIntl := &Provider{Name: "wb-intl", Kind: "workbuddy-intl", BaseURL: up2.URL + "/v2", WB: &WorkBuddyCred{UID: "i", AccessToken: "at-1"}}
	s.store.UpsertProvider(pIntl)
	resp, body = postJSON(t, app, "/api/providers/"+pIntl.ID+"/wb-checkin", `{}`)
	if resp.StatusCode != 200 {
		t.Fatalf("国际版签到应成功: %d %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, `"already_checked_in":false`) || !strings.Contains(body, `"credit":25`) || !strings.Contains(body, `"message":"签到成功（+25 积分）"`) {
		t.Fatalf("国际版签到响应应含积分与文案: %s", body)
	}
	if len(statusBody) != 0 {
		t.Fatalf("活动状态请求体应为空 JSON: %v", statusBody)
	}
	if statusHdr.Get("Authorization") != "Bearer at-1" || statusHdr.Get("X-User-Id") != "i" || statusHdr.Get("User-Agent") != workbuddy.CheckinUserAgent() || statusHdr.Get("X-IDE-Type") != "WorkBuddy" {
		t.Fatalf("国际版活动状态请求头不对: %v", statusHdr)
	}
	if checkinHdr.Get("User-Agent") != workbuddy.CheckinUserAgent() || checkinHdr.Get("Origin") != "https://www.codebuddy.ai" {
		t.Fatalf("国际版签到请求头不对: %v", checkinHdr)
	}
	if (*hits)["daily-checkin"].Load() != 2 || (*hits)["get-user-resource"].Load() != 2 {
		t.Fatalf("国际版应各调一次签到与余额接口: daily=%d resource=%d", (*hits)["daily-checkin"].Load(), (*hits)["get-user-resource"].Load())
	}
	if st, _ := s.store.Provider(pIntl.ID); st.WB == nil || st.WB.LastCheckinDay != workbuddy.CheckinDay(time.Now()) {
		t.Fatalf("国际版签到日期应落盘: %#v", st.WB)
	}

	// 企业账号：不签个人到，改查企业积分（credit 10 / limit 2000 → 剩 1990）
	pEnt := &Provider{Name: "wb-ent", Kind: "workbuddy", BaseURL: up2.URL + "/v2",
		WB: &WorkBuddyCred{UID: "e", AccessToken: "at-1", EnterpriseID: "ent-9"}}
	s.store.UpsertProvider(pEnt)
	resp, body = postJSON(t, app, "/api/providers/"+pEnt.ID+"/wb-checkin", `{}`)
	if resp.StatusCode != 200 || !strings.Contains(body, "企业账号") || !strings.Contains(body, `"remain":1990`) {
		t.Fatalf("企业签到应走积分刷新: %d %s", resp.StatusCode, body)
	}
	if (*hits)["daily-checkin"].Load() != 2 { // 国内 + 国际个人各一次，企业没有再签
		t.Fatalf("企业账号不应调用个人签到: %d", (*hits)["daily-checkin"].Load())
	}
}

func TestWBUsageHandler(t *testing.T) {
	up, _ := wbBillingUpstream(t, func(w http.ResponseWriter) {}, `{"code":0,"data":{}}`,
		`{"code":0,"data":{"credit":10,"limitNum":-1}}`)
	s, app := newTestServer(t)
	p, _ := addWBProviderModel(t, s, up.URL, "glm-5.0",
		&WorkBuddyCred{UID: "u", AccessToken: "at-1", EnterpriseID: "ent-1"})
	resp, body := postJSON(t, app, "/api/providers/"+p.ID+"/wb-usage", `{}`)
	if resp.StatusCode != 200 || !strings.Contains(body, `"unlimited":true`) {
		t.Fatalf("余额查询应返回无限额度: %d %s", resp.StatusCode, body)
	}
	if st, _ := s.store.Provider(p.ID); st.WB.Usage == nil || !st.WB.Usage.Unlimited {
		t.Fatalf("快照应落盘: %#v", st.WB.Usage)
	}
}

// ── 国际版（WorkBuddy AI）签到 ─────────────────────────────────────────────

// wbIntlUpstream 国际版计费伪造上游：活动状态 / 提交签到 / 额度摘要 / 额度 / 续期
// 各自可控，并统计各端点命中次数。summary 为 nil 时额度摘要按成功返回。
func wbIntlUpstream(t *testing.T, status, claim, summary func(http.ResponseWriter, *http.Request)) (*httptest.Server, *map[string]*atomic.Int32) {
	t.Helper()
	hits := map[string]*atomic.Int32{
		"checkin-activity-status": {}, "daily-checkin": {}, "get-user-resource-summary": {},
		"get-user-resource": {}, "refresh": {},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v2/billing/meter/checkin-activity-status", func(w http.ResponseWriter, r *http.Request) {
		hits["checkin-activity-status"].Add(1)
		status(w, r)
	})
	mux.HandleFunc("POST /v2/billing/meter/daily-checkin", func(w http.ResponseWriter, r *http.Request) {
		hits["daily-checkin"].Add(1)
		claim(w, r)
	})
	mux.HandleFunc("POST /billing/meter/get-user-resource-summary", func(w http.ResponseWriter, r *http.Request) {
		hits["get-user-resource-summary"].Add(1)
		if summary != nil {
			summary(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"data":{}}`)
	})
	mux.HandleFunc("POST /v2/billing/meter/get-user-resource", func(w http.ResponseWriter, r *http.Request) {
		hits["get-user-resource"].Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"data":{}}`)
	})
	mux.HandleFunc("POST /v2/plugin/auth/token/refresh", func(w http.ResponseWriter, r *http.Request) {
		hits["refresh"].Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"data":{"accessToken":"at-new","refreshToken":"rt-new","expiresIn":3600}}`)
	})
	up := httptest.NewServer(mux)
	t.Cleanup(up.Close)
	return up, &hits
}

func addWBIntlProvider(t *testing.T, s *Server, endpoint string, cred *WorkBuddyCred) *Provider {
	t.Helper()
	p := &Provider{Name: "wb-intl-p", Kind: "workbuddy-intl", BaseURL: endpoint + "/v2", WB: cred}
	s.store.UpsertProvider(p)
	return p
}

// 国际版签到：先查活动状态，仅在活动进行中且当天未签时提交；成功后记录当天已签。
func TestWBCheckinIntlClaim(t *testing.T) {
	var statusHdr, claimHdr http.Header
	var claimBody []byte
	up, hits := wbIntlUpstream(t,
		func(w http.ResponseWriter, r *http.Request) {
			statusHdr = r.Header.Clone()
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"code":0,"data":{"active":true,"today_checked_in":false,"daily_credit":25}}`)
		},
		func(w http.ResponseWriter, r *http.Request) {
			claimHdr = r.Header.Clone()
			claimBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"code":0,"data":{"credit":25,"streak_days":3,"message":"签到成功，连续签到3天"}}`)
		}, nil)
	s, _ := newTestServer(t)
	p := addWBIntlProvider(t, s, up.URL, &WorkBuddyCred{UID: "u-i", AccessToken: "at-i"})
	res, err := s.wbAdapter().Checkin(*p)
	if err != nil || res == nil {
		t.Fatalf("国际版签到应成功: res=%+v err=%v", res, err)
	}
	if res.Already || res.Inactive || res.Ineligible || res.Credit != 25 || res.Streak != 3 || res.Message != "签到成功，连续签到3天" {
		t.Fatalf("签到结果不对: %+v", res)
	}
	if (*hits)["checkin-activity-status"].Load() != 1 || (*hits)["daily-checkin"].Load() != 1 {
		t.Fatalf("应各请求一次: status=%d claim=%d", (*hits)["checkin-activity-status"].Load(), (*hits)["daily-checkin"].Load())
	}
	if string(claimBody) != "{}" {
		t.Fatalf("签到请求体应为空 JSON: %q", claimBody)
	}
	if statusHdr.Get("Authorization") != "Bearer at-i" || statusHdr.Get("X-User-Id") != "u-i" ||
		statusHdr.Get("User-Agent") != workbuddy.CheckinUserAgent() || statusHdr.Get("X-IDE-Type") != "WorkBuddy" {
		t.Fatalf("活动状态请求头不对: %v", statusHdr)
	}
	if claimHdr.Get("User-Agent") != workbuddy.CheckinUserAgent() || claimHdr.Get("Origin") != "https://www.codebuddy.ai" ||
		claimHdr.Get("Referer") != "https://www.codebuddy.ai/" || claimHdr.Get("Accept-Language") != "en-US" {
		t.Fatalf("签到请求头不对: %v", claimHdr)
	}
	if st, _ := s.store.Provider(p.ID); st.WB == nil || st.WB.LastCheckinDay != workbuddy.CheckinDay(time.Now()) {
		t.Fatalf("应记录当天已签: %#v", st.WB)
	}
}

// 活动状态已签（today_checked_in）：不提交签到，记为已签；活动未开启：结果为 inactive 且不记已签。
func TestWBCheckinIntlAlreadyAndInactive(t *testing.T) {
	t.Run("今日已签", func(t *testing.T) {
		up, hits := wbIntlUpstream(t,
			func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"code":0,"data":{"active":true,"today_checked_in":true,"today_credit":25,"streak_days":4}}`)
			},
			func(w http.ResponseWriter, r *http.Request) { t.Error("已签时不应再提交签到") }, nil)
		s, _ := newTestServer(t)
		p := addWBIntlProvider(t, s, up.URL, &WorkBuddyCred{UID: "u-i", AccessToken: "at-i"})
		res, err := s.wbAdapter().Checkin(*p)
		if err != nil || res == nil || !res.Already || res.Credit != 25 || res.Streak != 4 {
			t.Fatalf("应返回已签结果: res=%+v err=%v", res, err)
		}
		if (*hits)["daily-checkin"].Load() != 0 {
			t.Fatalf("已签时不应提交签到: %d", (*hits)["daily-checkin"].Load())
		}
		if st, _ := s.store.Provider(p.ID); st.WB.LastCheckinDay != workbuddy.CheckinDay(time.Now()) {
			t.Fatalf("应记录当天已签: %q", st.WB.LastCheckinDay)
		}
	})
	t.Run("活动未开启", func(t *testing.T) {
		up, hits := wbIntlUpstream(t,
			func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"code":0,"data":{"active":false,"today_checked_in":false}}`)
			},
			func(w http.ResponseWriter, r *http.Request) { t.Error("活动未开启时不应提交签到") }, nil)
		s, _ := newTestServer(t)
		p := addWBIntlProvider(t, s, up.URL, &WorkBuddyCred{UID: "u-i", AccessToken: "at-i"})
		res, err := s.wbAdapter().Checkin(*p)
		if err != nil || res == nil || !res.Inactive || res.Already {
			t.Fatalf("应返回 inactive: res=%+v err=%v", res, err)
		}
		if (*hits)["daily-checkin"].Load() != 0 {
			t.Fatalf("活动未开启时不应提交签到: %d", (*hits)["daily-checkin"].Load())
		}
		if st, _ := s.store.Provider(p.ID); st.WB.LastCheckinDay != "" {
			t.Fatalf("未签到不应记录日期: %q", st.WB.LastCheckinDay)
		}
	})
}

// 业务码 1002 无资格：结果 ineligible，不重试、不记已签。
func TestWBCheckinIntlIneligibleNoRetry(t *testing.T) {
	old := workbuddy.CheckinRetryDelay
	workbuddy.CheckinRetryDelay = 0
	t.Cleanup(func() { workbuddy.CheckinRetryDelay = old })

	up, hits := wbIntlUpstream(t,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"code":0,"data":{"active":true,"today_checked_in":false}}`)
		},
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			fmt.Fprint(w, `{"code":1002,"msg":"not eligible"}`)
		}, nil)
	s, _ := newTestServer(t)
	p := addWBIntlProvider(t, s, up.URL, &WorkBuddyCred{UID: "u-i", AccessToken: "at-i"})
	res, err := s.wbAdapter().Checkin(*p)
	if err != nil || res == nil || !res.Ineligible || res.Message != "not eligible" || res.Already {
		t.Fatalf("应返回 ineligible: res=%+v err=%v", res, err)
	}
	if st, _ := s.store.Provider(p.ID); st.WB.LastCheckinDay != "" {
		t.Fatalf("无资格不应记录已签: %q", st.WB.LastCheckinDay)
	}
	// 自动签到轮转不把「无资格」当失败重试：一轮只请求一次提交
	s.wbAdapter().CheckinRound(time.Now())
	if got := (*hits)["daily-checkin"].Load(); got != 2 { // 1 次手动 + 1 次轮转，无额外重试
		t.Fatalf("无资格不应触发重试: 提交请求 %d 次", got)
	}
}

// 签到 401 而额度摘要可读：登录有效，是上游要求官方客户端，记为 ineligible，不续期。
func TestWBCheckinIntlOwnApp401(t *testing.T) {
	up, hits := wbIntlUpstream(t,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"code":0,"data":{"active":true,"today_checked_in":false}}`)
		},
		func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) }, nil)
	s, _ := newTestServer(t)
	p := addWBIntlProvider(t, s, up.URL, &WorkBuddyCred{UID: "u-i", AccessToken: "at-i", RefreshToken: "rt-i",
		ExpiresAt: workbuddy.TimePtr(time.Now().Add(time.Hour))})
	res, err := s.wbAdapter().Checkin(*p)
	if err != nil || res == nil || !res.Ineligible || !strings.Contains(res.Message, "官方客户端") || res.Already {
		t.Fatalf("应返回需官方客户端的 ineligible: res=%+v err=%v", res, err)
	}
	if (*hits)["get-user-resource-summary"].Load() != 1 || (*hits)["refresh"].Load() != 0 {
		t.Fatalf("应探测额度摘要且不续期: summary=%d refresh=%d", (*hits)["get-user-resource-summary"].Load(), (*hits)["refresh"].Load())
	}
	if st, _ := s.store.Provider(p.ID); st.WB.LastCheckinDay != "" {
		t.Fatalf("未签到不应记录日期: %q", st.WB.LastCheckinDay)
	}
}

// 签到 401 且额度摘要也 401（真凭证失效）：强制续期一次并用新 token 重试。
func TestWBCheckinIntlRefreshExpiredToken(t *testing.T) {
	var claims atomic.Int32
	var claimHdrs []string
	up, hits := wbIntlUpstream(t,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"code":0,"data":{"active":true,"today_checked_in":false}}`)
		},
		func(w http.ResponseWriter, r *http.Request) {
			claimHdrs = append(claimHdrs, r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			if claims.Add(1) == 1 {
				w.WriteHeader(401)
				fmt.Fprint(w, `{"code":401,"msg":"token expired"}`)
				return
			}
			fmt.Fprint(w, `{"code":0,"data":{"credit":25}}`)
		},
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(401)
			fmt.Fprint(w, `{"code":401,"msg":"token expired"}`)
		})
	s, _ := newTestServer(t)
	p := addWBIntlProvider(t, s, up.URL, &WorkBuddyCred{UID: "u-i", AccessToken: "at-old", RefreshToken: "rt-i",
		ExpiresAt: workbuddy.TimePtr(time.Now().Add(time.Hour))})
	res, err := s.wbAdapter().Checkin(*p)
	if err != nil || res == nil || res.Already || res.Ineligible || res.Credit != 25 {
		t.Fatalf("续期重试后应签到成功: res=%+v err=%v", res, err)
	}
	if (*hits)["refresh"].Load() != 1 {
		t.Fatalf("凭证失效应强制续期一次: %d", (*hits)["refresh"].Load())
	}
	if len(claimHdrs) != 2 || claimHdrs[0] != "Bearer at-old" || claimHdrs[1] != "Bearer at-new" {
		t.Fatalf("重试应使用续期后的新 token: %v", claimHdrs)
	}
	if st, _ := s.store.Provider(p.ID); st.WB == nil || st.WB.AccessToken != "at-new" || st.WB.LastCheckinDay != workbuddy.CheckinDay(time.Now()) {
		t.Fatalf("续期结果与签到日期应落盘: %#v", st.WB)
	}
}

// 自动签到轮转纳入国际版：一轮签到后同日重跑不再请求，余额快照仍刷新。
func TestWBCheckinRoundIncludesIntl(t *testing.T) {
	up, hits := wbIntlUpstream(t,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"code":0,"data":{"active":true,"today_checked_in":false}}`)
		},
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"code":0,"data":{"credit":25}}`)
		}, nil)
	s, _ := newTestServer(t)
	p := addWBIntlProvider(t, s, up.URL, &WorkBuddyCred{UID: "u-i", AccessToken: "at-i"})
	now := time.Now()
	s.wbAdapter().CheckinRound(now)
	s.wbAdapter().CheckinRound(now)
	if got := (*hits)["daily-checkin"].Load(); got != 1 {
		t.Fatalf("国际版同日应只签到一次，实际 %d 次", got)
	}
	if got := (*hits)["get-user-resource"].Load(); got != 2 {
		t.Fatalf("每轮都应刷新余额，实际 %d 次", got)
	}
	if st, _ := s.store.Provider(p.ID); st.WB == nil || st.WB.LastCheckinDay != workbuddy.CheckinDay(now) {
		t.Fatalf("签到日期应按北京时间落盘: %#v", st.WB)
	}
}
