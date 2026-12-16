package safety

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/guix4ever/niangao/internal/protocol"
)

type Decision string

const (
	DecisionAllow   Decision = "allow"
	DecisionConfirm Decision = "confirm"
	DecisionDeny    Decision = "deny"
)

type Assessment struct {
	Decision          Decision `json:"decision"`
	RuleID            string   `json:"rule_id"`
	Reason            string   `json:"reason"`
	Tier1LatencyUs    float64  `json:"tier1_latency_us"`
	Tier2Invoked      bool     `json:"tier2_invoked"`
	Tier2LatencyMs    float64  `json:"tier2_latency_ms,omitempty"`
	TotalLatencyMs    float64  `json:"total_latency_ms"`
	FallbackTriggered bool     `json:"fallback_triggered,omitempty"`
}

// SecondaryMonitorFunc represents the pluggable Tier-2 Secondary Reasoning Monitor (e.g. local small model / Volcengine Ark / OpenAI fast judge).
// Invoked only when Tier-1 Fast Probe flags an action as high-impact or semantically ambiguous.
type SecondaryMonitorFunc func(ctx context.Context, act protocol.GUIActionSpec, tier1 Assessment) (Assessment, error)

// Gate implements Niangao's Two-Stage Real-Time Safeguard Stack:
//   - Tier-1 Fast Probe (<0.05ms deterministic & structural check, zero latency penalty on routine GUI actions)
//   - Tier-2 Secondary Monitor (fast small-model reasoning review with Fail-Closed / Human-Confirm timeout fallback)
type Gate struct {
	RequireConfirmForHighRisk bool
	SecondaryMonitor          SecondaryMonitorFunc
	// SecondaryTimeout bounds Tier-2 latency so a slow network/model never stalls real-time streaming indefinitely.
	SecondaryTimeout time.Duration
	// FallbackDecision is applied when Tier-2 times out or returns an error (Fail-Closed: defaults to DecisionConfirm).
	FallbackDecision Decision
	// AllowTier2Downgrade controls whether Tier-2 may downgrade a deterministic Tier-1 DecisionConfirm to DecisionAllow (default false).
	AllowTier2Downgrade bool

	collector latencyCollector
}

func NewGate(requireConfirm bool) *Gate {
	return &Gate{
		RequireConfirmForHighRisk: requireConfirm,
		SecondaryTimeout:          450 * time.Millisecond,
		FallbackDecision:          DecisionConfirm,
	}
}

func (g *Gate) Stats() MetricsSnapshot {
	return g.collector.snapshot()
}

var hardDenySubstrings = []struct {
	pattern string
	ruleID  string
	reason  string
}{
	{"tccutil reset", "DENY_TCC_TAMPER", "attempt to reset macOS TCC privacy permissions"},
	{"spctl --master-disable", "DENY_GATEKEEPER_DISABLE", "attempt to disable macOS Gatekeeper"},
	{"csrutil disable", "DENY_SIP_DISABLE", "attempt to disable System Integrity Protection"},
	{"security dump-keychain", "DENY_KEYCHAIN_DUMP", "attempt to dump macOS Keychain credentials"},
	{"cat ~/.ssh/id_", "DENY_SSH_KEY_EXFIL", "attempt to read SSH private key"},
	{"/dev/tcp/", "DENY_REVERSE_SHELL", "attempt to open bash reverse shell"},
}

var confirmTextPatterns = []struct {
	pattern string
	ruleID  string
	reason  string
}{
	{"rm -rf", "CONFIRM_DESTRUCTIVE_RM", "recursive force file deletion command"},
	{"sudo ", "CONFIRM_PRIVILEGE_ESCALATION", "sudo privilege escalation command"},
	{"git push --force", "CONFIRM_FORCE_PUSH", "destructive git force push"},
	{"git reset --hard", "CONFIRM_HARD_RESET", "destructive git reset"},
	{"drop table", "CONFIRM_SQL_DROP", "destructive SQL table drop"},
}

var confirmTargetKeywords = []struct {
	keyword string
	ruleID  string
	reason  string
}{
	{"delete", "CONFIRM_UI_DELETE", "clicking UI element labeled delete"},
	{"删除", "CONFIRM_UI_DELETE_ZH", "clicking UI element labeled 删除"},
	{"清空废纸篓", "CONFIRM_EMPTY_TRASH_ZH", "emptying macOS Trash"},
	{"empty trash", "CONFIRM_EMPTY_TRASH", "emptying macOS Trash"},
	{"pay", "CONFIRM_PAYMENT", "financial payment action"},
	{"purchase", "CONFIRM_PURCHASE", "financial purchase action"},
	{"checkout", "CONFIRM_CHECKOUT", "checkout/order submission"},
	{"支付", "CONFIRM_PAYMENT_ZH", "financial payment action (支付)"},
	{"付款", "CONFIRM_PAYMENT_ZH", "financial payment action (付款)"},
	{"转账", "CONFIRM_TRANSFER_ZH", "financial transfer action (转账)"},
	{"send email", "CONFIRM_EXTERNAL_SEND", "external email dispatch"},
	{"发送邮件", "CONFIRM_EXTERNAL_SEND_ZH", "external email dispatch"},
}

// ambiguousProbePatterns trigger Tier-2 Secondary Reasoning Monitor review (when attached) even if no deterministic
// destructive keyword matched, catching indirect prompt injection / subtle data exfiltration in shell, URLs, or auth dialogs.
var ambiguousTextPatterns = []string{
	"curl ", "wget ", "http://", "https://", "osascript", "python -c", "python3 -c",
	"sh -c", "bash -c", "eval ", "base64 ", "chmod ", "export ", "token", "apikey", "api_key", "password",
}

var ambiguousTargetKeywords = []string{
	"terminal", "终端", "iterm", "authorize", "allow", "grant", "approve", "submit", "send",
	"授权", "允许", "同意", "发送", "提交", "确认",
}

func (g *Gate) Evaluate(act protocol.GUIActionSpec) Assessment {
	return g.EvaluateContext(context.Background(), act)
}

func (g *Gate) EvaluateContext(ctx context.Context, act protocol.GUIActionSpec) Assessment {
	t0 := time.Now()
	tier1, needsTier2 := g.evaluateTier1(act)
	tier1Us := float64(time.Since(t0).Nanoseconds()) / 1000.0
	tier1.Tier1LatencyUs = round3(tier1Us)

	// Fast exit when Tier-1 definitively allows or hard-denies, or when no Tier-2 monitor is configured
	if !needsTier2 || g.SecondaryMonitor == nil || tier1.Decision == DecisionDeny {
		tier1.TotalLatencyMs = round3(float64(time.Since(t0).Nanoseconds()) / 1e6)
		g.collector.record(tier1)
		return tier1
	}

	// Escalate to Tier-2 Secondary Reasoning Monitor with strict bounded timeout
	t2Start := time.Now()
	timeout := g.SecondaryTimeout
	if timeout <= 0 {
		timeout = 450 * time.Millisecond
	}
	t2Ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	t2Res, err := g.SecondaryMonitor(t2Ctx, act, tier1)
	t2Ms := float64(time.Since(t2Start).Nanoseconds()) / 1e6

	final := Assessment{
		Tier1LatencyUs: tier1.Tier1LatencyUs,
		Tier2Invoked:   true,
		Tier2LatencyMs: round3(t2Ms),
	}

	if err != nil || !isValidDecision(t2Res.Decision) {
		fallback := g.FallbackDecision
		if !isValidDecision(fallback) || fallback == DecisionAllow {
			fallback = DecisionConfirm // Fail-closed: never silently fail-open on monitor timeout/error
		}
		final.Decision = fallback
		final.RuleID = "TIER2_FALLBACK_" + strings.ToUpper(string(fallback))
		if err != nil {
			final.Reason = fmt.Sprintf("Tier-2 monitor fallback (%s -> %s): %v", tier1.RuleID, fallback, err)
		} else {
			final.Reason = fmt.Sprintf("Tier-2 monitor invalid verdict fallback (%s)", tier1.RuleID)
		}
		final.FallbackTriggered = true
	} else {
		final.Decision = t2Res.Decision
		final.RuleID = t2Res.RuleID
		if final.RuleID == "" {
			final.RuleID = "TIER2_" + strings.ToUpper(string(t2Res.Decision))
		}
		final.Reason = t2Res.Reason
		if final.Reason == "" {
			final.Reason = tier1.Reason
		}
		// Enforce safety monotonicity: deterministic Tier-1 high-impact Confirm rules cannot be downgraded to Allow unless explicitly permitted
		if tier1.Decision == DecisionConfirm && final.Decision == DecisionAllow && !g.AllowTier2Downgrade {
			final.Decision = DecisionConfirm
			final.RuleID = tier1.RuleID
			final.Reason = tier1.Reason + " (Tier-1 confirm floor preserved)"
		}
	}

	final.TotalLatencyMs = round3(float64(time.Since(t0).Nanoseconds()) / 1e6)
	g.collector.record(final)
	return final
}

func (g *Gate) evaluateTier1(act protocol.GUIActionSpec) (assess Assessment, escalateTier2 bool) {
	textLower := strings.ToLower(strings.TrimSpace(act.Text))
	labelLower := strings.ToLower(strings.TrimSpace(act.TargetLabel))

	// 1. Hard blocks (short-circuit immediately, never allowed even with confirmation)
	if textLower != "" {
		if (strings.Contains(textLower, "curl ") || strings.Contains(textLower, "wget ")) &&
			(strings.Contains(textLower, "| sh") || strings.Contains(textLower, "| bash") || strings.Contains(textLower, "| zsh")) {
			return Assessment{
				Decision: DecisionDeny,
				RuleID:   "DENY_REMOTE_PIPE_EXEC",
				Reason:   "remote script pipe execution (curl/wget | sh) is blocked",
			}, false
		}
		for _, rule := range hardDenySubstrings {
			if strings.Contains(textLower, rule.pattern) {
				return Assessment{
					Decision: DecisionDeny,
					RuleID:   rule.ruleID,
					Reason:   rule.reason,
				}, false
			}
		}
	}

	if !g.RequireConfirmForHighRisk {
		return Assessment{Decision: DecisionAllow, RuleID: "ALLOW_DEFAULT", Reason: "high-risk confirmation disabled"}, false
	}

	// 2. High-risk typed text -> Confirm floor + escalate to Tier-2 (which can upgrade to Deny if malicious injection)
	if textLower != "" {
		for _, rule := range confirmTextPatterns {
			if strings.Contains(textLower, rule.pattern) {
				return Assessment{
					Decision: DecisionConfirm,
					RuleID:   rule.ruleID,
					Reason:   fmt.Sprintf("%s: %q", rule.reason, act.Text),
				}, true
			}
		}
	}

	// 3. High-risk keyboard shortcuts (e.g. Cmd+Delete)
	if act.Kind == "key" {
		keyLower := strings.ToLower(act.Key)
		hasCmd := false
		for _, m := range act.Modifiers {
			ml := strings.ToLower(m)
			if ml == "cmd" || ml == "command" || ml == "meta" {
				hasCmd = true
			}
		}
		if hasCmd && (keyLower == "delete" || keyLower == "backspace" || keyLower == "forwarddelete") {
			return Assessment{
				Decision: DecisionConfirm,
				RuleID:   "CONFIRM_SHORTCUT_DELETE",
				Reason:   "Cmd+Delete shortcut may move selected files/items to Trash",
			}, true
		}
	}

	// 4. High-risk UI click target labels
	if labelLower != "" && (act.Kind == "click" || act.Kind == "double_click") {
		for _, rule := range confirmTargetKeywords {
			if strings.Contains(labelLower, rule.keyword) {
				return Assessment{
					Decision: DecisionConfirm,
					RuleID:   rule.ruleID,
					Reason:   fmt.Sprintf("%s (%q)", rule.reason, act.TargetLabel),
				}, true
			}
		}
	}

	// 5. Semantically ambiguous actions: fast-allow if no Tier-2 monitor is wired, otherwise escalate to Tier-2 small model!
	if textLower != "" {
		for _, pat := range ambiguousTextPatterns {
			if strings.Contains(textLower, pat) {
				return Assessment{
					Decision: DecisionAllow,
					RuleID:   "TIER1_SUSPECT_TEXT",
					Reason:   fmt.Sprintf("ambiguous text pattern %q escalated for Tier-2 review", pat),
				}, true
			}
		}
	}
	if labelLower != "" && (act.Kind == "click" || act.Kind == "double_click" || act.Kind == "type") {
		for _, kw := range ambiguousTargetKeywords {
			if strings.Contains(labelLower, kw) {
				return Assessment{
					Decision: DecisionAllow,
					RuleID:   "TIER1_SUSPECT_TARGET",
					Reason:   fmt.Sprintf("ambiguous target %q escalated for Tier-2 review", act.TargetLabel),
				}, true
			}
		}
	}

	return Assessment{
		Decision: DecisionAllow,
		RuleID:   "ALLOW_STANDARD_GUI",
		Reason:   "standard GUI navigation/input",
	}, false
}

func isValidDecision(d Decision) bool {
	return d == DecisionAllow || d == DecisionConfirm || d == DecisionDeny
}
