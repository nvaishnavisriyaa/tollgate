package gateway

import (
	"io"
	"strings"
	"testing"
)

// readIn reads s through a usageScanner in pieces of the given size, so
// lines are split across reads.
func readIn(t *testing.T, s string, size int) (string, []float64) {
	t.Helper()
	var reports []float64
	u := newUsageScanner(io.NopCloser(strings.NewReader(s)), func(n float64, _ bool) { reports = append(reports, n) })
	var out strings.Builder
	buf := make([]byte, size)
	for {
		n, err := u.Read(buf)
		out.Write(buf[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	u.Close()
	return out.String(), reports
}

func TestUsageScanner(t *testing.T) {
	stream := "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\r\n\r\n" +
		"data: {\"choices\":[],\"usage\":{\"total_tokens\":12}}\n\n" +
		"data: [DONE]\n\n"
	for _, size := range []int{1, 3, 7, 4096} {
		out, reports := readIn(t, stream, size)
		if out != stream {
			t.Fatalf("size %d: stream was altered", size)
		}
		if len(reports) != 1 || reports[0] != 12 {
			t.Fatalf("size %d: reports %v, want [12] exactly once", size, reports)
		}
	}
}

func TestUsageScannerKeepsLastRunningTotal(t *testing.T) {
	stream := "data: {\"usage\":{\"total_tokens\":3}}\n\n" +
		"data: {\"usage\":{\"total_tokens\":8}}\n\n"
	if _, r := readIn(t, stream, 5); len(r) != 1 || r[0] != 8 {
		t.Fatalf("got %v, want [8]", r)
	}
}

func TestUsageScannerGroqFormat(t *testing.T) {
	stream := "data: {\"choices\":[],\"x_groq\":{\"usage\":{\"total_tokens\":21}}}\n\n"
	if _, r := readIn(t, stream, 16); len(r) != 1 || r[0] != 21 {
		t.Fatalf("got %v, want [21]", r)
	}
}

func TestUsageScannerSkipsHugeLines(t *testing.T) {
	stream := "data: \"usage\"" + strings.Repeat("x", maxLine*2) + "\n\n" +
		"data: {\"usage\":{\"total_tokens\":5}}\n\n"
	out, r := readIn(t, stream, 4096)
	if out != stream {
		t.Fatal("stream was altered")
	}
	if len(r) != 1 || r[0] != 5 {
		t.Fatalf("got %v, want [5]", r)
	}
}

func TestUsageScannerNoUsage(t *testing.T) {
	if _, r := readIn(t, "data: {\"choices\":[]}\n\ndata: [DONE]\n\n", 8); len(r) != 0 {
		t.Fatalf("reported %v with no usage in the stream", r)
	}
}
