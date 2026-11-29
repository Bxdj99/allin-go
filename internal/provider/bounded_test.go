package provider

import (
	"errors"
	"io"
	"strings"
	"testing"
)

// 超过上限要报错，不能截断。
func TestReadBoundedRejects(t *testing.T) {
	big := strings.Repeat("x", 100)
	if _, err := ReadBounded(strings.NewReader(big), 50); !errors.Is(err, ErrResponseTooLarge) {
		t.Errorf("应报 ErrResponseTooLarge，实际 %v", err)
	}
}

// 恰好等于上限要放行（边界不能差一）。
func TestReadBoundedExactLimit(t *testing.T) {
	body := strings.Repeat("x", 50)
	got, err := ReadBounded(strings.NewReader(body), 50)
	if err != nil {
		t.Fatalf("等于上限应放行，实际 %v", err)
	}
	if len(got) != 50 {
		t.Errorf("应读到 50 字节，实际 %d", len(got))
	}
}

// 非法 UTF-8 要报错。
func TestReadBoundedUTF8Invalid(t *testing.T) {
	// 0xff 不是合法 UTF-8 起始字节
	if _, err := ReadBoundedUTF8(strings.NewReader("\xff\xfe"), 0); err == nil {
		t.Error("非法 UTF-8 应报错")
	}
}

// 合法 UTF-8 正常返回。
func TestReadBoundedUTF8OK(t *testing.T) {
	s, err := ReadBoundedUTF8(strings.NewReader("你好世界"), 0)
	if err != nil {
		t.Fatalf("应成功，实际 %v", err)
	}
	if s != "你好世界" {
		t.Errorf("内容不对: %q", s)
	}
}

// SSE 正常按行读。
func TestBoundedSSEReadLine(t *testing.T) {
	r := NewBoundedSSEReader(strings.NewReader("data: a\n\ndata: b\n"), 0)
	defer r.Close()
	l1, err := r.ReadLine()
	if err != nil || l1 != "data: a" {
		t.Errorf("第一行应 data: a，实际 %q err=%v", l1, err)
	}
	l2, err := r.ReadLine()
	if err != nil || l2 != "" {
		t.Errorf("第二行应为空，实际 %q err=%v", l2, err)
	}
	l3, err := r.ReadLine()
	if err != nil || l3 != "data: b" {
		t.Errorf("第三行应 data: b，实际 %q err=%v", l3, err)
	}
	if _, err := r.ReadLine(); err != io.EOF {
		t.Errorf("结束应返回 EOF，实际 %v", err)
	}
}

// SSE 单行超限要报错，不能无限增长。
func TestBoundedSSEReadLineTooLong(t *testing.T) {
	long := "data: " + strings.Repeat("x", 100)
	r := NewBoundedSSEReader(strings.NewReader(long+"\n"), 20)
	defer r.Close()
	if _, err := r.ReadLine(); err == nil {
		t.Error("超长行应报错")
	}
}

// 行尾 \r\n 与 \n 都要正确剥离。
func TestBoundedSSEReadLineCRLF(t *testing.T) {
	r := NewBoundedSSEReader(strings.NewReader("a\r\nb\nc\r"), 0)
	defer r.Close()
	for _, want := range []string{"a", "b", "c"} {
		got, err := r.ReadLine()
		if err != nil {
			t.Fatalf("读 %q 失败: %v", want, err)
		}
		if got != want {
			t.Errorf("期望 %q，实际 %q", want, got)
		}
	}
}

// Close 之后占用必须归零。
func TestBoundedSSERelease(t *testing.T) {
	before := SSEActiveBytes()
	r := NewBoundedSSEReader(strings.NewReader("data: hello\n"), 0)
	if _, err := r.ReadLine(); err != nil {
		t.Fatal(err)
	}
	if SSEActiveBytes() <= before {
		t.Error("读了一行后应登记占用")
	}
	r.Close()
	if SSEActiveBytes() != before {
		t.Errorf("Close 后应归零，实际 %d（before %d）", SSEActiveBytes(), before)
	}
}
