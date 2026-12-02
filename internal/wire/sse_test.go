package wire

import (
	"bytes"
	"testing"
)

// 终帧可能被拆到多次 Write 里，Done 仍须置位；未收到终帧时保持 false。
func TestSnifferDoneTracksTerminalFrame(t *testing.T) {
	var sink bytes.Buffer
	sn := &Sniffer{W: &sink}

	sn.Write([]byte("data: {\"choices\":[]}\n\ndata: [DONE]\n\n"))
	if !sn.Done {
		t.Fatal("整帧透传后 Done 应为 true")
	}
	if sink.String() != "data: {\"choices\":[]}\n\ndata: [DONE]\n\n" {
		t.Fatalf("透传字节被改动: %q", sink.String())
	}

	sink.Reset()
	split := &Sniffer{W: &sink}
	split.Write([]byte("data: {\"choices\":[]}\n\ndata: [DO"))
	if split.Done {
		t.Fatal("终帧不完整时 Done 应为 false")
	}
	split.Write([]byte("NE]\n\n"))
	if !split.Done {
		t.Fatal("终帧跨 Write 拼接后 Done 应为 true")
	}

	plain := &Sniffer{W: &sink}
	plain.Write([]byte("data: {\"choices\":[]}\n\n"))
	if plain.Done {
		t.Fatal("没有终帧时 Done 应为 false")
	}
}
