package adapter

// 本文件测试 approval.go 中不依赖 Kiro CLI 的纯函数（任务 22.1）：approval.resolve 的 summary、审批针对的操作与动作标签。
// 经 Fake 的完整流程见 approval_flow_test.go。

import (
	"errors"
	"strings"
	"testing"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

// approvalTestUnitApproval 返回一个待处理审批的快照：两个选项，第二个没有名称。
func approvalTestUnitApproval() kiro.Approval {
	return kiro.Approval{ApprovalRequest: kiro.ApprovalRequest{
		RequestID: "perm-unit-1",
		SessionID: "sess_unit",
		Options: []kiro.PermissionOption{
			{OptionID: "accept", Name: "Allow", Kind: kiro.PermissionAllowOnce},
			{OptionID: "always-reject", Name: "  ", Kind: kiro.PermissionRejectAlways},
		},
	}}
}

// 覆盖：需求 16.4（approval.resolve 说明用户的选择）、需求 16.6 与 16.10（补充说明已投递，或未公布 _session/steer 时的固定说明
// “Kiro 不支持在任务进行中追加消息，补充说明未发送，请在任务结束后再发送”）、需求 16.8 与 16.9（中断、Turn 结束、会话关闭、
// adapter.close 与进程退出时以 cancelled 收敛的说明）
func TestApprovalResolveSummary(t *testing.T) {
	ap := approvalTestUnitApproval()
	selected := func(optionID string) kiro.ApprovalSettlement {
		return kiro.ApprovalSettlement{Approval: ap, Outcome: kiro.SelectedOutcome(optionID), Reason: kiro.SettleResolved}
	}
	cancelled := func(reason kiro.ApprovalSettleReason) kiro.ApprovalSettlement {
		return kiro.ApprovalSettlement{Approval: ap, Outcome: kiro.CancelledOutcome(), Reason: reason}
	}
	replyFailed := selected("accept")
	replyFailed.Err = errors.New("连接已关闭")
	for _, c := range []struct {
		name  string
		st    kiro.ApprovalSettlement
		input approvalInput
		want  string
	}{
		{"选择了选项", selected("accept"), approvalInputNone, "审批已处理：已选择“Allow”"},
		{"选项没有名称时用 optionId", selected("always-reject"), approvalInputNone, "审批已处理：已选择“always-reject”"},
		{"补充说明已投递", selected("accept"), approvalInputSteered, "审批已处理：已选择“Allow”，补充说明已发送给 Kiro"},
		{"未公布 steer", selected("accept"), approvalInputDropped, "Kiro 不支持在任务进行中追加消息，补充说明未发送，请在任务结束后再发送"},
		{"回复写出失败", replyFailed, approvalInputDropped, "审批结果未能发送给 Kiro CLI"},
		{"中断", cancelled(kiro.SettleInterrupted), approvalInputNone, "任务已中断，审批已取消"},
		{"Turn 结束", cancelled(kiro.SettleTurnEnded), approvalInputNone, "任务已结束，未处理的审批已取消"},
		{"会话关闭", cancelled(kiro.SettleSessionClosed), approvalInputNone, "会话已关闭，未处理的审批已取消"},
		{"adapter.close", cancelled(kiro.SettleManagerClosed), approvalInputNone, "插件正在关闭，未处理的审批已取消"},
		{"进程退出", cancelled(kiro.SettleProcessExited), approvalInputNone, "Kiro CLI 进程已退出，未处理的审批已取消"},
		{"未知原因", cancelled("unknown"), approvalInputNone, "审批已取消"},
	} {
		if got := approvalResolveSummary(c.st, c.input); got != c.want {
			t.Errorf("%s：summary = %q，应为 %q", c.name, got, c.want)
		}
	}
}

// 覆盖：需求 16.1（approval.required 的 summary 说明审批针对的操作：agent 写的工具说明，没有时取命令文本）、需求 16.2 与
// 16.7（动作只认请求提供的 optionId，标签为 name）
func TestApprovalSubjectAndOptions(t *testing.T) {
	ap := approvalTestUnitApproval()
	ap.ToolTitle = "  列出\n当前   目录 "
	ap.Command = "ls -la"
	if got := approvalSubject(ap); got != "列出 当前 目录" {
		t.Errorf("工具说明的空白应折叠为单个空格，实际为 %q", got)
	}
	ap.ToolTitle = ""
	if got := approvalSubject(ap); got != "ls -la" {
		t.Errorf("没有工具说明时应取命令文本，实际为 %q", got)
	}
	ap.Command = ""
	ap.ToolCall.Title = "echo fallback"
	if got := approvalSubject(ap); got != "echo fallback" {
		t.Errorf("没有命令文本时应取 toolCall.title，实际为 %q", got)
	}
	ap.ToolCall.Title = " "
	if got := approvalSubject(ap); got != approvalSubjectFallback {
		t.Errorf("都没有时应为 %q，实际为 %q", approvalSubjectFallback, got)
	}
	ap.ToolTitle = strings.Repeat("长", approvalSubjectRunes+50)
	if got := []rune(approvalSubject(ap)); len(got) != approvalSubjectRunes || got[len(got)-1] != '…' {
		t.Errorf("过长的工具说明应截断到 %d 个字符并以省略号结尾，实际为 %d 个字符", approvalSubjectRunes, len(got))
	}

	for _, c := range []struct {
		optionID  string
		ok        bool
		wantLabel string
	}{
		{"accept", true, "Allow"},
		{"always-reject", true, "always-reject"},
		{"allow", false, "allow"},
		{"", false, ""},
	} {
		if _, ok := approvalOption(ap, c.optionID); ok != c.ok {
			t.Errorf("approvalOption(%q) 的 ok = %v，应为 %v", c.optionID, ok, c.ok)
		}
		if got := approvalOptionLabel(ap, c.optionID); got != c.wantLabel {
			t.Errorf("approvalOptionLabel(%q) = %q，应为 %q", c.optionID, got, c.wantLabel)
		}
	}
}
