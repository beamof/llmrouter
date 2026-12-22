package workbuddy

// ─────────────── WorkBuddy 计费：签到与余额查询 ───────────────
//
// 协议对齐 ccLoad internal/codebuddyauth（其 UPSTREAM.md 有 2026-09-12 三个真实
// 渠道的实测记录）：
//   · 签到（国内版个人账号）：POST {endpoint}/v2/billing/meter/daily-checkin（空
//     JSON）。上游把所有非成功结果都编成 HTTP 400 + code 10001，只有 msg 区分语义：
//     「今天已签到，请明天再来 / 今日已签到」= 幂等成功；「签到活动未开启或
//     已过期」、企业版「企业账号不支持该操作」都表示签到并未发生，按失败处理。
//     幂等判定依赖上游中文文案，上游改措辞会退化为报错而非假成功。
//   · 签到（国际版 / WorkBuddy AI 个人账号）：5.12.5 起与国际版桌面端同协议，先读
//     /v2/billing/meter/checkin-activity-status（{active, today_checked_in,
//     today_credit, streak_days}），仅在活动进行中且当天未签时才提交
//     /v2/billing/meter/daily-checkin；业务拒绝有明确码：1001 已签、1002 无资格、
//     1003 活动结束。5.12.0 起桌面端签到请求用 Electron 应用 UA（与额度读取的
//     WorkBuddy/<app> 不同），见 wbCheckinHeader。
//     签到 401 但额度读取正常：上游要求官方客户端设备令牌，记为不具备资格（本地不
//     能解验证码/造设备令牌），不当作登录失效。
//   · 个人余额：POST {endpoint}/v2/billing/meter/get-user-resource（当前有效套餐
//     筛选条件），按周期剩余量聚合，周期字段缺失回退总剩余量，负值截零；缺总额
//     时不输出 total/used（前端不画进度）。
//   · 企业余额（enterpriseId 非空）：POST {endpoint}/v2/billing/meter/get-enterprise-
//     user-usage（空 JSON）。credit=周期已用积分、limitNum=成员周期总额度，剩余 =
//     max(0, limitNum-credit)，limitNum=-1 表示无限额度；积分保留小数，个人资源包
//     的空 Accounts 不能当零余额。
// 计费请求沿用控制面（续期/目录）的官方客户端来源指纹：上游对无 UA/Origin 的裸请求
// 风控更严，计费前先补齐。refresh token 只允许出现在续期接口，签到/余额请求绝不携带。

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"llmrouter/internal/domain"
	"math"
	rand "math/rand/v2"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// WBUsage 一次余额查询的安全快照（存进凭证，随状态文件落盘）

// checkinBusinessCode 国内版旧签到接口的通用业务拒绝码（所有非成功都是它）
const checkinBusinessCode = 10001

// 国际版（以及新版桌面端）签到接口的明确业务码
const (
	checkinAlreadyCode    = 1001 // 今天已签到
	checkinIneligibleCode = 1002 // 账号不具备参与资格
	checkinEndedCode      = 1003 // 活动已结束
)

// checkinAlreadyMarker 上游「当天已签到」幂等成功的文案特征（国内版旧协议只有这一种措辞族）
const checkinAlreadyMarker = "已签到"

// 签到与配套额度探测的接口路径
const (
	checkinStatusPath    = "/v2/billing/meter/checkin-activity-status"
	checkinClaimPath     = "/v2/billing/meter/daily-checkin"
	checkinSummaryPath   = "/billing/meter/get-user-resource-summary"
	wbIntlAppVersion     = "5.12.5" // 国际版桌面端版本（其 product.json 开启签到）
	wbCheckinChromeVer   = "138.0.7204.251"
	wbCheckinElectronVer = "37.10.3"
)

// wbAPIError 计费上游的业务错误（保留状态码与业务码供语义判定）
type wbAPIError struct {
	Status int
	Code   int64
	Msg    string
}

func (e *wbAPIError) Error() string {
	if e.Msg != "" {
		return fmt.Sprintf("上游 HTTP %d（code %d）: %s", e.Status, e.Code, e.Msg)
	}
	return fmt.Sprintf("上游 HTTP %d（code %d）", e.Status, e.Code)
}

// wbBillingHeader 计费接口的请求头：官方客户端来源指纹 + 鉴权/账号身份。
// 与续期/目录共用控制面头族；refresh token 只出现在续期接口，这里不带。
func wbBillingHeader(e *wbEdition, cred *WorkBuddyCred) http.Header {
	return wbFrameworkHeader(e, cred)
}

// wbCheckinUserAgent 国际版签到接口的桌面 Electron User-Agent：5.12.0 起客户端
// 用应用的 Electron UA 发签到请求，而不是额度读取的 WorkBuddy/<app>（参考
// @magpie-community/opencode-workbuddy-auth 的 checkinAgent）。平台口径同其实现：
// macOS 用 Macintosh，其余用 Windows。
func wbCheckinUserAgent() string {
	osToken := "Windows NT 10.0; Win64; x64"
	if runtime.GOOS == "darwin" {
		osToken = "Macintosh; Intel Mac OS X 10_15_7"
	}
	return "Mozilla/5.0 (" + osToken + ") AppleWebKit/537.36 (KHTML, like Gecko) " +
		"WorkBuddyAI/" + wbIntlAppVersion + " workbuddy-ai/" + wbIntlAppVersion +
		" Chrome/" + wbCheckinChromeVer + " Electron/" + wbCheckinElectronVer + " Safari/537.36"
}

// wbCheckinHeader 签到接口请求头：控制面指纹之上，国际版改用桌面 Electron UA 并带
// X-IDE-Type: WorkBuddy。国内版维持既有控制面 CLI 头族。
func wbCheckinHeader(e *wbEdition, cred *WorkBuddyCred) http.Header {
	h := wbFrameworkHeader(e, cred)
	if e != nil && e.intl {
		h.Set("User-Agent", wbCheckinUserAgent())
		h.Set("X-IDE-Type", "WorkBuddy")
	}
	return h
}

// billingPost 发一个计费 POST 并解开 {code, msg, data} 信封；code 非 0 时返回
// *wbAPIError。发之前按需懒续期（与对话路径一致）。
func (a *Adapter) billingPost(p Provider, path string, body []byte) (map[string]any, error) {
	return a.billingPostWith(p, wbBillingHeader, path, body)
}

// billingPostWith 同 billingPost，但允许指定请求头构造（签到接口按地区不同）。
func (a *Adapter) billingPostWith(p Provider, header func(*wbEdition, *WorkBuddyCred) http.Header, path string, body []byte) (map[string]any, error) {
	e, cred := wbOf(p)
	if e == nil || cred == nil || cred.AccessToken == "" {
		return nil, fmt.Errorf("未导入 WorkBuddy 凭证")
	}
	if cred.RefreshToken != "" && wbTokenExpiring(cred.Expires()) {
		if nc, rerr := a.refreshToken(p, false); rerr == nil {
			cred = nc
		} else {
			// 不能静默：临期续期失败后仍会拿旧 token 发计费请求，上游多半回 401/5xx。
			a.rt.Logf(LogEntry{Level: "warn", Kind: domain.KindUpstream, ProviderID: p.ID,
				Message: "WorkBuddy token 临期续期失败（沿用现有 token）", Detail: rerr.Error()})
		}
	}
	req, err := http.NewRequest(http.MethodPost, wbEndpoint(p)+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header = header(e, cred)
	cli, cerr := a.rt.Clients.For(p, 20*time.Second)
	if cerr != nil {
		return nil, cerr
	}
	resp, err := cli.Do(req)
	if err != nil {
		return nil, fmt.Errorf("计费请求失败: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var v struct {
		Code    *float64        `json:"code"`
		Msg     string          `json:"msg"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		// 非 JSON 响应（WAF/代理 HTML、空体）带上开头片段，便于区分风控页与上游故障。
		if resp.StatusCode >= 400 {
			return nil, &wbAPIError{Status: resp.StatusCode, Code: -1,
				Msg: "非 JSON 响应: " + wbBodySnippet(b)}
		}
		return nil, fmt.Errorf("计费响应不是合法 JSON（HTTP %d）: %s", resp.StatusCode, wbBodySnippet(b))
	}
	// HTTP 层已报错但信封里没有可用的业务码（code 缺失或为 0）：不能当成功吞掉。
	if resp.StatusCode >= 400 && (v.Code == nil || *v.Code == 0) {
		msg := v.Msg
		if msg == "" {
			msg = v.Message
		}
		if msg == "" {
			msg = wbBodySnippet(b)
		}
		code := int64(-1)
		if v.Code != nil {
			code = int64(*v.Code)
		}
		return nil, &wbAPIError{Status: resp.StatusCode, Code: code, Msg: msg}
	}
	if v.Code != nil && *v.Code != 0 {
		msg := v.Msg
		if msg == "" {
			msg = v.Message
		}
		if msg == "" && resp.StatusCode >= 500 {
			msg = wbBodySnippet(b)
		}
		return nil, &wbAPIError{Status: resp.StatusCode, Code: int64(*v.Code), Msg: msg}
	}
	var data map[string]any
	if len(v.Data) > 0 && json.Unmarshal(v.Data, &data) == nil {
		return data, nil
	}
	return map[string]any{}, nil
}

// wbBodySnippet 截取响应体开头，最多 300 个字符（按 rune 截断，不会切坏中文）。
func wbBodySnippet(b []byte) string {
	return fmt.Sprintf("%.300s", strings.TrimSpace(string(b)))
}

// CheckinResult 一次签到的结果：Already / Inactive / Ineligible 互斥，三者都未置位
// 即本次签到成功。Credit/Streak 是上游给出的本次（或今天）获得的积分与连续天数。
// 这些结果都不是错误：只有请求失败或上游未明确分类的拒绝才以 error 返回。
type CheckinResult struct {
	Already    bool    `json:"already"`              // 今天已签过（幂等成功）
	Inactive   bool    `json:"inactive,omitempty"`   // 活动未开启或已结束，今天不签
	Ineligible bool    `json:"ineligible,omitempty"` // 账号不具备签到资格（含需官方 App）
	Credit     float64 `json:"credit,omitempty"`
	Streak     int     `json:"streak,omitempty"`
	Message    string  `json:"message,omitempty"`
}

// checkin 个人账号每日签到（国内版与 WorkBuddy AI 国际版各自走对应协议）。
// 企业账号不走个人签到（上游拒绝），由调用方分流。
// 成功与「上游说已签过」都会把当天记为已签到，当天后续时点不再请求签到接口。
// 凭证失效（401 / 12153）时强制续期一次并重试，避免过期 token 让签到直接失败。
func (a *Adapter) checkin(p Provider) (*CheckinResult, error) {
	e, cred := wbOf(p)
	if e == nil || cred == nil {
		return nil, fmt.Errorf("provider 缺少 WorkBuddy 凭证")
	}
	once := func() (*CheckinResult, error) {
		if e.intl {
			return a.checkinIntlOnce(p)
		}
		return a.checkinCNOnce(p)
	}
	res, err := once()
	if err == nil {
		return res, nil
	}
	var ae *wbAPIError
	if !errors.As(err, &ae) || !wbCheckinAuthError(ae) {
		return res, err
	}
	if _, rerr := a.refreshToken(p, true); rerr != nil {
		a.rt.Logf(LogEntry{Level: "warn", Kind: domain.KindCheckin, ProviderID: p.ID,
			Message: "WorkBuddy 签到凭证失效，续期失败", Detail: rerr.Error()})
		return res, err
	}
	a.rt.Logf(LogEntry{Level: "warn", Kind: domain.KindCheckin, ProviderID: p.ID,
		Message: "WorkBuddy 签到凭证已失效，已自动续期并重试"})
	// 重试必须用续期后的新凭证（store 里的 provider 已换新），否则还是拿旧 token。
	if np, ok := a.rt.Store.Provider(p.ID); ok {
		p = np
	}
	return once()
}

// checkinCNOnce 国内版个人账号签到：发一次 daily-checkin 并按上游文案判定幂等。
func (a *Adapter) checkinCNOnce(p Provider) (*CheckinResult, error) {
	_, err := a.billingPost(p, checkinClaimPath, []byte("{}"))
	if err == nil {
		a.rt.Store.UpdateWBCheckinDay(p.ID, checkinDay(time.Now()))
		return &CheckinResult{}, nil
	}
	var ae *wbAPIError
	if errors.As(err, &ae) {
		if res, ok := wbCheckinRefused(ae); ok {
			if res.Already { // 上游说今天已签过（可能来自官方客户端）：同样记为今天已签
				a.rt.Store.UpdateWBCheckinDay(p.ID, checkinDay(time.Now()))
			}
			return res, nil
		}
	}
	return nil, err
}

// checkinIntlOnce 国际版（WorkBuddy AI）签到：先读活动状态，仅在活动进行中且今天未签
// 时才提交签到（避免活动未开启时的无意义请求）。已签、未开启、无资格均作为结果返回。
func (a *Adapter) checkinIntlOnce(p Provider) (*CheckinResult, error) {
	status, err := a.billingPostWith(p, wbCheckinHeader, checkinStatusPath, []byte("{}"))
	if err != nil {
		var ae *wbAPIError
		if errors.As(err, &ae) {
			if res, ok := wbCheckinRefused(ae); ok {
				if res.Already {
					a.rt.Store.UpdateWBCheckinDay(p.ID, checkinDay(time.Now()))
				}
				return res, nil
			}
		}
		return nil, err
	}
	if !wbCheckinActive(status) {
		return &CheckinResult{Inactive: true, Message: "签到活动未开启或已过期"}, nil
	}
	if wbCheckinTodayCheckedIn(status) {
		a.rt.Store.UpdateWBCheckinDay(p.ID, checkinDay(time.Now()))
		return &CheckinResult{
			Already: true,
			Credit:  wbCheckinStatusCredit(status),
			Streak:  int(wbNumValue(status["streak_days"])),
		}, nil
	}
	data, err := a.billingPostWith(p, wbCheckinHeader, checkinClaimPath, []byte("{}"))
	if err != nil {
		var ae *wbAPIError
		if errors.As(err, &ae) {
			// 签到 401 而额度读取正常：登录有效，是上游要求官方客户端设备令牌（本地不
			// 能解验证码/造设备令牌），记为不具备资格；两项都 401 才按登录失效续期重试。
			if ae.Status == http.StatusUnauthorized && a.checkinCreditsReadable(p) {
				return &CheckinResult{Ineligible: true, Message: "签到需在 WorkBuddy AI 官方客户端内完成（登录有效，非凭证失效）"}, nil
			}
			if res, ok := wbCheckinRefused(ae); ok {
				if res.Already {
					a.rt.Store.UpdateWBCheckinDay(p.ID, checkinDay(time.Now()))
				}
				return res, nil
			}
		}
		return nil, err
	}
	a.rt.Store.UpdateWBCheckinDay(p.ID, checkinDay(time.Now()))
	return &CheckinResult{
		Credit:  wbNumValue(data["credit"]),
		Streak:  int(wbNumValue(data["streak_days"])),
		Message: wbStrValue(data["message"]),
	}, nil
}

// wbCheckinRefused 把签到接口的业务拒绝映射成结果：上游明确给出的「已签 / 无资格 /
// 活动结束」是可判定的结果而非失败；其余返回 ok=false，仍由调用方按错误处理。
// 国内版旧协议用通用码 10001 + 文案「已签到」，新版/国际版用明确码 1001/1002/1003。
func wbCheckinRefused(ae *wbAPIError) (*CheckinResult, bool) {
	if ae == nil {
		return nil, false
	}
	switch {
	case ae.Code == checkinAlreadyCode,
		ae.Code == checkinBusinessCode && strings.Contains(ae.Msg, checkinAlreadyMarker):
		return &CheckinResult{Already: true, Message: ae.Msg}, true
	case ae.Code == checkinIneligibleCode:
		return &CheckinResult{Ineligible: true, Message: ae.Msg}, true
	case ae.Code == checkinEndedCode:
		return &CheckinResult{Inactive: true, Message: ae.Msg}, true
	}
	return nil, false
}

// checkinCreditsReadable 用同一凭证读一次额度摘要，判断 401 是否只是签到接口的要求。
func (a *Adapter) checkinCreditsReadable(p Provider) bool {
	_, err := a.billingPost(p, checkinSummaryPath, []byte("{}"))
	return err == nil
}

// wbCheckinActive 活动状态响应里的 active（缺字段按未开启处理）。
func wbCheckinActive(status map[string]any) bool {
	b, _ := status["active"].(bool)
	return b
}

// wbCheckinTodayCheckedIn 活动状态里的 today_checked_in（兼容 camelCase 形态）。
func wbCheckinTodayCheckedIn(status map[string]any) bool {
	for _, k := range []string{"today_checked_in", "todayCheckedIn"} {
		if v, ok := status[k].(bool); ok {
			return v
		}
	}
	return false
}

// wbCheckinStatusCredit 已签时展示的积分：today_credit 优先，缺省用 daily_credit。
func wbCheckinStatusCredit(status map[string]any) float64 {
	for _, k := range []string{"today_credit", "daily_credit"} {
		if n := wbNumValue(status[k]); n > 0 {
			return n
		}
	}
	return 0
}

// wbNumValue 把上游 JSON 数值（number 或数字字符串）转为 float64，无法解析时为 0。
func wbNumValue(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return f
	}
	return 0
}

// wbStrValue 取可选的字符串字段。
func wbStrValue(v any) string {
	s, _ := v.(string)
	return s
}

// wbCheckinAuthError 签到响应是否属于「凭证失效」（需要强制续期后重试）。
func wbCheckinAuthError(ae *wbAPIError) bool {
	return ae != nil && (ae.Status == http.StatusUnauthorized || ae.Code == 12153)
}

// checkinDay 签到的日期口径：北京时间（WorkBuddy 按 UTC+8 计一天，不随服务器时区漂移）
func checkinDay(now time.Time) string { return now.In(wbCheckinLoc).Format("2006-01-02") }

// wbCheckedInToday 当天是否已签到成功（本地记录，用于跳过后面的签到时点）
func wbCheckedInToday(cred *WorkBuddyCred, now time.Time) bool {
	return cred != nil && cred.LastCheckinDay == checkinDay(now)
}

// userResource 查询余额：企业账号走企业积分接口，其余走个人资源包接口。
// 查询成功后把快照写进凭证。
func (a *Adapter) userResource(p Provider) (*WBUsage, error) {
	_, cred := wbOf(p)
	if cred == nil {
		return nil, fmt.Errorf("provider 缺少 WorkBuddy 凭证")
	}
	var (
		u   *WBUsage
		err error
	)
	if cred.EnterpriseID != "" {
		u, err = a.enterpriseUsage(p)
	} else {
		u, err = a.personalUsage(p)
	}
	if err != nil {
		return nil, err
	}
	a.rt.Store.UpdateWBUsage(p.ID, u)
	return u, nil
}

// personalUsage 个人资源包余额：按当前有效套餐查询，周期口径优先、缺总额不凑数。
func (a *Adapter) personalUsage(p Provider) (*WBUsage, error) {
	now := time.Now()
	body, _ := json.Marshal(map[string]any{
		"PageNumber": 1, "PageSize": 100, "ProductCode": "p_tcaca",
		"Status":                   []int{0, 3},
		"PackageEndTimeRangeBegin": now.Format("2006-01-02 15:04:05"),
		"PackageEndTimeRangeEnd":   now.Add(365 * 101 * 24 * time.Hour).Format("2006-01-02 15:04:05"),
	})
	data, err := a.billingPost(p, "/v2/billing/meter/get-user-resource", body)
	if err != nil {
		return nil, err
	}
	resp, _ := data["Response"].(map[string]any)
	inner, _ := resp["Data"].(map[string]any)
	accounts, _ := inner["Accounts"].([]any)
	u := &WBUsage{CheckedAt: now}
	var total float64
	complete := true
	for _, aa := range accounts {
		raw, err := json.Marshal(aa)
		if err != nil {
			continue
		}
		var a struct {
			CapacityRemain      float64  `json:"CapacityRemain"`
			CapacitySize        *float64 `json:"CapacitySize"`
			CycleCapacityRemain float64  `json:"CycleCapacityRemain"`
			CycleCapacitySize   float64  `json:"CycleCapacitySize"`
			CycleCapacityUsed   float64  `json:"CycleCapacityUsed"`
		}
		if json.Unmarshal(raw, &a) != nil {
			continue
		}
		remain := a.CapacityRemain
		var size *float64
		switch {
		case a.CycleCapacitySize > 0: // 周期字段齐全：周期口径
			remain, size = a.CycleCapacityRemain, &a.CycleCapacitySize
		case a.CycleCapacityRemain > 0 || a.CycleCapacityUsed > 0: // 有周期用量无总额：现算
			remain = a.CycleCapacityRemain
			t := math.Max(0, remain) + math.Max(0, a.CycleCapacityUsed)
			size = &t
		default: // 无周期信息：总剩余口径
			size = a.CapacitySize
		}
		u.Remain += math.Max(0, remain)
		if size == nil || *size < 0 {
			complete = false
		} else {
			total += *size
		}
	}
	if complete { // 缺任一套餐总额时不输出 total/used，避免画出错误进度
		used := math.Max(0, total-u.Remain)
		u.Total, u.Used = &total, &used
	}
	return u, nil
}

// enterpriseUsage 企业成员积分：credit=周期已用、limitNum=周期总额度（-1 无限）。
// 积分保留小数。
func (a *Adapter) enterpriseUsage(p Provider) (*WBUsage, error) {
	data, err := a.billingPost(p, "/v2/billing/meter/get-enterprise-user-usage", []byte("{}"))
	if err != nil {
		return nil, err
	}
	credit, okC := data["credit"].(float64)
	limit, okL := data["limitNum"].(float64)
	if !okC || !okL || credit < 0 || (limit < 0 && limit != -1) {
		return nil, fmt.Errorf("企业积分响应缺少有效额度字段")
	}
	u := &WBUsage{CheckedAt: time.Now()}
	if limit == -1 {
		u.Unlimited = true
		u.Used = &credit
		return u, nil
	}
	remain := math.Max(0, limit-credit)
	u.Remain, u.Total, u.Used = remain, &limit, &credit
	return u, nil
}

// ── 定时签到 ──────────────────────────────────────────────────────────────

// checkinHour, checkinMinute 每日自动签到基线时点：每天 09:45（北京时间）
const checkinHour, checkinMinute = 9, 45

// wbCheckinLoc 签到日与签到时刻的固定口径：北京时间（不随服务器时区漂移）
var wbCheckinLoc = time.FixedZone("CST", 8*60*60)

// 自动签到的时间参数。测试可置 0 关闭等待，生产默认值见下。
var (
	// CheckinJitterMax 每日时点的随机抖动上限；抖动按日期固定，同一天重启不会改变时点。
	CheckinJitterMax = 15 * time.Minute
	// CheckinRetryDelay 首次失败后到唯一一次重试之间的间隔。
	CheckinRetryDelay = time.Minute
	// CheckinAccountGapMin/Max 多账号之间的随机间隔，避免同一毫秒批量签到。
	CheckinAccountGapMin = time.Minute
	CheckinAccountGapMax = 3 * time.Minute
)

// wbDailyJitter 按北京日期生成的固定抖动：同一天内无论重启多少次，签到时刻都一样。
func wbDailyJitter(day time.Time) time.Duration {
	if CheckinJitterMax <= 0 {
		return 0
	}
	y, m, d := day.In(wbCheckinLoc).Date()
	seed := uint64(y)<<32 | uint64(m)<<16 | uint64(d)
	r := rand.New(rand.NewPCG(seed, 0x9e3779b97f4a7c15))
	seconds := int64(CheckinJitterMax / time.Second)
	if seconds <= 0 {
		return 0
	}
	return time.Duration(r.Int64N(seconds+1)) * time.Second
}

// wbAccountGap 多账号签到之间的随机间隔。
func wbAccountGap() time.Duration {
	lo, hi := CheckinAccountGapMin, CheckinAccountGapMax
	if lo < 0 {
		lo = 0
	}
	if hi <= lo {
		return lo
	}
	return lo + time.Duration(rand.Int64N(int64(hi-lo)))
}

// wbNextCheckinAt 下一个自动签到时点：北京时间 09:45 + 当日固定抖动；今天已过则取
// 明天。返回值带北京时间时区，Sleep/Until 仍按绝对时刻计算。
func wbNextCheckinAt(now time.Time) time.Time {
	bj := now.In(wbCheckinLoc)
	at := func(day time.Time) time.Time {
		base := time.Date(day.Year(), day.Month(), day.Day(), checkinHour, checkinMinute, 0, 0, wbCheckinLoc)
		return base.Add(wbDailyJitter(base))
	}
	if t := at(bj); bj.Before(t) {
		return t
	}
	return at(bj.AddDate(0, 0, 1))
}

// checkinLoop 后台定时签到：每天 09:45（北京时间）+ 当日抖动跑一轮。
func (a *Adapter) checkinLoop() {
	for {
		time.Sleep(time.Until(wbNextCheckinAt(time.Now())))
		a.checkinRound(time.Now())
	}
}

// wbCheckinOutcome 签到结果的展示文案。
func wbCheckinOutcome(res *CheckinResult) string {
	switch {
	case res == nil:
		return "签到成功"
	case res.Inactive:
		if res.Message != "" {
			return "签到活动未开启或已过期：" + res.Message
		}
		return "签到活动未开启或已过期"
	case res.Ineligible:
		if res.Message != "" {
			return "不具备签到资格：" + res.Message
		}
		return "不具备签到资格"
	case res.Already:
		if res.Credit > 0 {
			return fmt.Sprintf("今天已签到（+%g 积分）", res.Credit)
		}
		return "今天已签到（幂等）"
	default:
		if res.Credit > 0 {
			if res.Streak > 0 {
				return fmt.Sprintf("签到成功（+%g 积分，连续 %d 天）", res.Credit, res.Streak)
			}
			return fmt.Sprintf("签到成功（+%g 积分）", res.Credit)
		}
		return "签到成功"
	}
}

// checkinRound 一轮签到：国内版与国际版（WorkBuddy AI）的个人账号（有凭证、非企业）
// 签到并刷新余额快照。当天已签过的账号（如管理员手动签过）不再请求签到接口，只刷新
// 余额快照。企业账号不走个人签到，由管理员手动查积分。
// 首次签到失败后等待 CheckinRetryDelay 重试一次；无论重试成败都到此为止（下一次是
// 明天的定时任务），避免失败时对上游连环重试。多账号之间留随机间隔。
// 活动未开启 / 账号无资格是上游给出的明确结果，不当失败重试也不记当天已签。
func (a *Adapter) checkinRound(now time.Time) {
	var failed []Provider
	processed := 0
	for _, p := range a.rt.Store.AllProviders() {
		e, cred := wbOf(p)
		if e == nil || cred == nil || cred.AccessToken == "" || cred.EnterpriseID != "" {
			continue
		}
		if processed > 0 {
			time.Sleep(wbAccountGap())
		}
		processed++
		if !wbCheckedInToday(cred, now) {
			res, err := a.checkin(p)
			entry := LogEntry{Level: "info", Kind: domain.KindCheckin, ProviderID: p.ID,
				Message: fmt.Sprintf("WorkBuddy %s 自动签到：%s", p.Name, wbCheckinOutcome(res))}
			if err != nil {
				entry.Level = "warn"
				entry.Message = fmt.Sprintf("WorkBuddy %s 自动签到失败（稍后重试一次）", p.Name)
				entry.Detail = err.Error()
				failed = append(failed, p)
			} else if res != nil && res.Ineligible {
				entry.Level = "warn"
			}
			a.rt.Logf(entry)
		}
		if _, uerr := a.userResource(p); uerr != nil {
			a.rt.Logf(LogEntry{Level: "warn", Kind: domain.KindCheckin, ProviderID: p.ID,
				Message: fmt.Sprintf("WorkBuddy %s 余额刷新失败", p.Name), Detail: uerr.Error()})
		}
	}
	if len(failed) == 0 {
		return
	}
	// 唯一一次重试：等一分钟再试；无论成败都不再重试。
	if CheckinRetryDelay > 0 {
		time.Sleep(CheckinRetryDelay)
	}
	for _, p := range failed {
		res, err := a.checkin(p)
		if err != nil {
			a.rt.Logf(LogEntry{Level: "warn", Kind: domain.KindCheckin, ProviderID: p.ID,
				Message: fmt.Sprintf("WorkBuddy %s 自动签到重试失败（今天不再尝试）", p.Name),
				Detail:  err.Error()})
			continue
		}
		a.rt.Logf(LogEntry{Level: "info", Kind: domain.KindCheckin, ProviderID: p.ID,
			Message: fmt.Sprintf("WorkBuddy %s 自动签到重试：%s", p.Name, wbCheckinOutcome(res))})
		if _, uerr := a.userResource(p); uerr != nil {
			a.rt.Logf(LogEntry{Level: "warn", Kind: domain.KindCheckin, ProviderID: p.ID,
				Message: fmt.Sprintf("WorkBuddy %s 余额刷新失败", p.Name), Detail: uerr.Error()})
		}
	}
}
