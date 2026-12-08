package host

import "testing"

func TestTurnLimit(t *testing.T) {
	cases := []struct {
		total uint64
		want  uint32
	}{
		{0, 2},
		{5 * gib, 2},
		{5*gib + 1, 8},
		{10 * gib, 8},
		{10*gib + 1, 16},
		{64 * gib, 16},
	}
	for _, c := range cases {
		if got := turnLimit(c.total); got != c.want {
			t.Errorf("turnLimit(%d) = %d, want %d", c.total, got, c.want)
		}
	}
}

func TestMemoryLevel(t *testing.T) {
	// 8 GiB total: critical = max(256 MiB, 512 MiB) = 512 MiB,
	// low = max(576 MiB, 1 GiB, min(512 MiB, 1.6 GiB)) = 1 GiB.
	total := uint64(8 * gib)
	cases := []struct {
		available uint64
		want      string
	}{
		{0, "critical"},
		{512 * mib, "critical"},
		{512*mib + 1, "low"},
		{1 * gib, "low"},
		{1*gib + 1, "ok"},
		{8 * gib, "ok"},
	}
	for _, c := range cases {
		if got := memoryLevel(total, c.available); got != c.want {
			t.Errorf("memoryLevel(%d, %d) = %q, want %q", total, c.available, got, c.want)
		}
	}
}

func TestMeminfo(t *testing.T) {
	total, available := meminfo()
	if total == 0 {
		t.Fatal("meminfo total is 0 on a live Linux host")
	}
	if available == 0 || available > total {
		t.Errorf("meminfo available = %d, total = %d", available, total)
	}
}

func TestSelfRSSAndThreads(t *testing.T) {
	if rss := selfRSSKB(); rss == 0 {
		t.Error("selfRSSKB is 0")
	}
	if threads := selfThreads(); threads == 0 {
		t.Error("selfThreads is 0")
	}
}

func TestLoad1(t *testing.T) {
	if load := load1(); load == "" {
		t.Error("load1 is empty")
	}
}

func TestHostname(t *testing.T) {
	if name := hostname(); name == "" {
		t.Error("hostname is empty")
	}
}
