package logger

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// 无 % 动词时 args 必须原样透传为日志属性，不得被静默丢弃
// （回归：logf 曾在 format 不含 % 时只传 msg，附加字段整批丢失）。
// format 走变量：vet 的 printf 检查只对常量 format 强制"动词与参数匹配"，
// 动态 format（如 gorm DbLog 透传）正是本用例覆盖的场景。
func TestLogfKeepsArgsWithoutVerb(t *testing.T) {
	var buf bytes.Buffer
	l, err := NewFromConfig(syncBufCfg(), WithWriter(&buf))
	if err != nil {
		t.Fatalf("NewFromConfig: %v", err)
	}

	format := "connection opened"
	l.Info(context.Background(), format, "conn", "c-1", "count", 3)

	out := buf.String()
	if !strings.Contains(out, `"conn":"c-1"`) {
		t.Fatalf("string arg dropped, output=%q", out)
	}
	if !strings.Contains(out, `"count":3`) {
		t.Fatalf("numeric arg dropped, output=%q", out)
	}
	if !strings.Contains(out, `"msg":"connection opened"`) {
		t.Fatalf("msg missing, output=%q", out)
	}
}

// 含 % 动词的路径保持 fmt.Sprintf 语义不变
func TestLogfSprintfWithVerb(t *testing.T) {
	var buf bytes.Buffer
	l, err := NewFromConfig(syncBufCfg(), WithWriter(&buf))
	if err != nil {
		t.Fatalf("NewFromConfig: %v", err)
	}

	l.Info(context.Background(), "hello %s count=%d", "world", 7)

	out := buf.String()
	if !strings.Contains(out, `"msg":"hello world count=7"`) {
		t.Fatalf("sprintf path broken, output=%q", out)
	}
}
