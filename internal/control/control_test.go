package control

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// listen serves sock with handle, one connection at a time: what it was asked, then what to do.
func listen(t *testing.T, handle func(req map[string]any, c net.Conn, r *bufio.Reader)) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sgc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			r := bufio.NewReader(c)
			line, _ := r.ReadBytes('\n')
			var req map[string]any
			_ = json.Unmarshal(line, &req)
			handle(req, c, r)
		}
	}()
	return sock
}

func answer(c net.Conn, s string) {
	_, _ = io.WriteString(c, s+"\n")
	_ = c.Close()
}

func TestAJobIsSentWithItsDefaultsAndItsResultRead(t *testing.T) {
	var got map[string]any
	sock := listen(t, func(req map[string]any, c net.Conn, _ *bufio.Reader) {
		got = req
		answer(c, `{"status":3,"output":"aGk=","out":{"r":"eA=="}}`)
	})
	res, err := Job(sock, "m", JobRequest{Cmd: "make", Env: map[string]string{"A": "1"}, Files: map[string][]byte{"in/x": []byte("hi")}})
	if err != nil {
		t.Fatal(err)
	}
	if *res.Status != 3 || string(res.Output) != "hi" || string(res.Out["r"]) != "x" {
		t.Errorf("result: %+v", res)
	}
	if got["mode"] != "job" || got["cmd"] != "make" || got["timeout"] != float64(DefaultTimeout) || got["files"].(map[string]any)["in/x"] != "aGk=" {
		t.Errorf("request: %v", got)
	}
}

func TestAJobFailsSayingWhy(t *testing.T) {
	if _, err := Job("/nonexistent/s.sock", "m", JobRequest{Cmd: "x"}); err == nil || !strings.HasPrefix(err.Error(), "m: ") {
		t.Errorf("no socket: %v", err)
	}
	if _, err := Job("/nonexistent/s.sock", "m", JobRequest{Cmd: "x", Timeout: -1}); err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Errorf("a negative timeout: %v", err)
	}
	for reply, want := range map[string]string{
		"":                   "stopped while the job ran",
		"not json":           "m: ",
		`{"error":"no cmd"}`: "no cmd",
	} {
		sock := listen(t, func(_ map[string]any, c net.Conn, _ *bufio.Reader) {
			if reply == "" {
				_ = c.Close()
				return
			}
			answer(c, reply)
		})
		if _, err := Job(sock, "m", JobRequest{Cmd: "x"}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", reply, err)
		}
	}
}

func TestSpawnAsksByNameAndChecksTheAnswer(t *testing.T) {
	var got map[string]any
	sock := listen(t, func(req map[string]any, c net.Conn, _ *bufio.Reader) {
		got = req
		answer(c, `{"pid":42,"socket":"/run/m.sock"}`)
	})
	s, err := Spawn(sock, "web", "")
	if err != nil || s.Pid != 42 || s.Socket != "/run/m.sock" || got["mode"] != "spawn" || got["name"] != "web" {
		t.Fatalf("%+v %v %v", s, err, got)
	}
	for reply, want := range map[string]string{
		`{"error":"10 machines are running"}`: "10 machines",
		`{}`:                                  "no machine in the answer",
		"":                                    "no answer",
	} {
		sock := listen(t, func(_ map[string]any, c net.Conn, _ *bufio.Reader) {
			if reply == "" {
				_ = c.Close()
				return
			}
			answer(c, reply)
		})
		if _, err := Spawn(sock, "web", ""); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", reply, err)
		}
	}
}

func TestConnectIsAStreamToTheGuestPort(t *testing.T) {
	// An echo after the answer; what the "guest" sends at once comes with the answer
	sock := listen(t, func(req map[string]any, c net.Conn, r *bufio.Reader) {
		_, _ = io.WriteString(c, `{"connected":8000}`+"\nhello ")
		go func() { _, _ = io.Copy(c, r); _ = c.Close() }()
	})
	c, err := Connect(sock, 8000)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	CloseWrite(c)
	got, _ := io.ReadAll(c)
	_ = c.Close()
	if string(got) != "hello ping" {
		t.Errorf("got %q", got)
	}

	refused := listen(t, func(_ map[string]any, c net.Conn, _ *bufio.Reader) { answer(c, `{"error":"connect: a port"}`) })
	if _, err := Connect(refused, 0); err == nil || !strings.Contains(err.Error(), "a port") {
		t.Errorf("refused: %v", err)
	}
	if _, err := Connect("/nonexistent/s.sock", 80); err == nil {
		t.Error("no socket: no error")
	}
}

func TestAlive(t *testing.T) {
	sock := listen(t, func(_ map[string]any, c net.Conn, _ *bufio.Reader) { _ = c.Close() })
	if !Alive(sock) {
		t.Error("a listening socket isn't alive")
	}
	if Alive(filepath.Join(filepath.Dir(sock), "none.sock")) {
		t.Error("no socket is alive")
	}
}

func TestSaveAsksForAPathAndSaysWhatWasWritten(t *testing.T) {
	var got map[string]any
	sock := listen(t, func(req map[string]any, c net.Conn, _ *bufio.Reader) {
		got = req
		answer(c, `{"saved":"/j/s.zst","bytes":17,"ms":4}`)
	})
	s, err := Save(sock, "/j/s.zst")
	if err != nil || s.Bytes != 17 || s.Ms != 4 || got["mode"] != "save" || got["path"] != "/j/s.zst" {
		t.Fatalf("%+v %v %v", s, err, got)
	}
	refused := listen(t, func(_ map[string]any, c net.Conn, _ *bufio.Reader) { answer(c, `{"error":"read-only"}`) })
	if _, err := Save(refused, "/x"); err == nil || err.Error() != "read-only" {
		t.Errorf("refused: %v", err)
	}
	if _, err := Save("/nonexistent/s.sock", "/x"); err == nil || !strings.HasPrefix(err.Error(), "save: ") {
		t.Errorf("no socket: %v", err)
	}
	// A spawn with a state names it
	sock = listen(t, func(req map[string]any, c net.Conn, _ *bufio.Reader) {
		got = req
		answer(c, `{"pid":7,"socket":"/r/m.sock"}`)
	})
	if _, err := Spawn(sock, "m", "/j/s.zst"); err != nil || got["state"] != "/j/s.zst" {
		t.Errorf("spawn with a state: %v %v", got, err)
	}
	if _, has := got["egress"]; has {
		t.Errorf("an egress not asked for was sent: %v", got)
	}
	// Its egress, and a directory of its own
	if _, err := SpawnWith(sock, "m", SpawnOptions{Egress: "https", Dir: "/j/.machines/m"}); err != nil || got["egress"] != "https" || got["dir"] != "/j/.machines/m" {
		t.Errorf("spawn with egress and dir: %v %v", got, err)
	}
}

// A job's request carries its workdir, limits and labels as the runtime reads them, only those
// set; its answer, what ended it
func TestAJobCarriesItsLimitsAndSaysWhatEndedIt(t *testing.T) {
	var got map[string]any
	sock := listen(t, func(req map[string]any, c net.Conn, _ *bufio.Reader) {
		got = req
		answer(c, `{"status":137,"output":"aGk=","out":{},"oom":true,"disk_full":true,"output_truncated":true,"cpu_time_exceeded":true,"killed":true,"ms":5}`)
	})
	req := JobRequest{
		Cmd: "make", Timeout: 9, Workdir: "/workspace", MemoryLimitMB: 128, CPUsLimit: 0.5, PidsLimit: 32,
		DiskLimitMB: 64, MaxRSSMB: 512, CPUTimeS: 10, OutputLimit: 1000, CopyLimitMB: 8, Egress: "https", ReadOnlyIn: true,
		Labels: map[string]string{"exclave.team": "t1"},
	}
	res, err := Job(sock, "m", req)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"mode": "job", "cmd": "make", "timeout": 9.0, "workdir": "/workspace", "memory_limit_mb": 128.0, "cpus_limit": 0.5,
		"pids_limit": 32.0, "disk_limit_mb": 64.0, "max_rss_mb": 512.0, "cpu_time_s": 10.0, "output_limit": 1000.0, "copy_limit_mb": 8.0,
		"egress": "https", "read_only_in": true, "labels": map[string]any{"exclave.team": "t1"},
	}
	for k, v := range want {
		if fmt.Sprint(got[k]) != fmt.Sprint(v) {
			t.Errorf("%s: %v, want %v", k, got[k], v)
		}
	}
	if *res.Status != 137 || !res.OOM || !res.DiskFull || !res.OutputTruncated || !res.CPUTimeExceeded || !res.Killed || string(res.Output) != "hi" {
		t.Errorf("result: %+v", res)
	}
	// Nothing asked: nothing sent
	if _, err := Job(sock, "m", JobRequest{Cmd: "x"}); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"workdir", "memory_limit_mb", "cpus_limit", "egress", "read_only_in", "labels", "output_limit"} {
		if _, has := got[k]; has {
			t.Errorf("%s sent unasked: %v", k, got)
		}
	}
}

// A job's output and out/ past what is kept are dropped as they are read, and counted
func TestAJobKeepsTheFirstOfItsOutput(t *testing.T) {
	big := strings.Repeat("x", 3<<20)
	sock := listen(t, func(req map[string]any, c net.Conn, r *bufio.Reader) {
		data, _ := json.Marshal(JobResult{
			Status: new(int), Output: []byte(big),
			Out: map[string][]byte{"a\"b.txt": []byte(big), "c.txt": []byte("small")}, Ms: 7,
		})
		_, _ = c.Write(append(data, '\n'))
		_ = c.Close()
	})
	res, err := JobLimited(context.Background(), sock, "m", JobRequest{Cmd: "x"}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	near := func(a, b int64) bool { return a-b < 4 && b-a < 4 }
	if len(res.Output) > 1<<20 || !near(int64(len(res.Output))+res.OutputCut, 3<<20) || res.Ms != 7 || res.Status == nil {
		t.Errorf("output: %d kept, %d cut: %+v", len(res.Output), res.OutputCut, res.Status)
	}
	kept := 0
	for _, f := range res.Out {
		kept += len(f)
	}
	if len(res.Out) != 2 || kept > 1<<20 || !near(int64(kept)+res.OutCut, 3<<20+5) || res.Out["a\"b.txt"] == nil {
		t.Errorf("out: %d files, %d kept, %d cut", len(res.Out), kept, res.OutCut)
	}
	// Nothing to keep back: all of it
	res, err = Job(sock, "m", JobRequest{Cmd: "x"})
	if err != nil || len(res.Output) != 3<<20 || res.OutputCut != 0 || len(res.Out["c.txt"]) != 5 {
		t.Errorf("whole: %v %d %d", err, len(res.Output), res.OutputCut)
	}
}

// A machine's answer to anything but a job is small: one that never ends its line isn't held
func TestAnAnswerIsReadUpToItsLimit(t *testing.T) {
	sent := make(chan int64, 1)
	sock := listen(t, func(_ map[string]any, c net.Conn, _ *bufio.Reader) {
		go func() {
			n, _ := io.CopyN(c, zeros{}, 64<<20)
			sent <- n
			_ = c.Close()
		}()
	})
	if _, err := Save(sock, "/x"); err == nil || !strings.Contains(err.Error(), "longer than") {
		t.Errorf("an endless answer: %v", err)
	}
	if n := <-sent; n > 8<<20 {
		t.Errorf("%d bytes of it read", n)
	}
}

type zeros struct{}

func (zeros) Read(b []byte) (int, error) {
	for i := range b {
		b[i] = '0'
	}
	return len(b), nil
}

// A job behind others says so, and has its own time from when it starts
func TestAJobWaitingItsTurnIsNotOutOfTime(t *testing.T) {
	old := jobSlack
	jobSlack = 300 * time.Millisecond
	t.Cleanup(func() { jobSlack = old })
	asked := make(chan map[string]any, 3)
	reply := func(after ...string) string {
		return listen(t, func(req map[string]any, c net.Conn, _ *bufio.Reader) {
			asked <- req
			go func() {
				for _, l := range after {
					time.Sleep(200 * time.Millisecond)
					if _, err := io.WriteString(c, l); err != nil {
						break
					}
				}
				time.Sleep(time.Second)
				_ = c.Close()
			}()
		})
	}
	req := JobRequest{Cmd: "x", Timeout: 0.05}
	// 400 ms in all, more than 350, but each part of it is less
	res, err := Job(reply("{\"started\":true}\n", `{"status":3,"output":""}`+"\n"), "m", req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status == nil || *res.Status != 3 {
		t.Errorf("result: %+v", res)
	}
	if got := <-asked; got["announce"] != true {
		t.Errorf("request: %v", got)
	}
	if _, err := Job(reply(), "m", req); err == nil || !strings.Contains(err.Error(), "still waiting its turn") {
		t.Errorf("never started: %v", err)
	}
	if _, err := Job(reply("{\"started\":true}\n"), "m", req); err == nil || strings.Contains(err.Error(), "turn") || !strings.Contains(err.Error(), "no answer") {
		t.Errorf("started, never answered: %v", err)
	}
}

// A job given up on (its caller gone) stops waiting
func TestAJobIsGivenUpWithItsContext(t *testing.T) {
	sock := listen(t, func(req map[string]any, c net.Conn, r *bufio.Reader) {
		// Never answers
		go func() { _, _ = io.Copy(io.Discard, r); _ = c.Close() }()
	})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(100 * time.Millisecond); cancel() }()
	begun := time.Now()
	if _, err := JobLimited(ctx, sock, "m", JobRequest{Cmd: "x"}, 0); err == nil || !strings.Contains(err.Error(), "given up") {
		t.Errorf("given up: %v", err)
	}
	if time.Since(begun) > 5*time.Second {
		t.Error("waited on")
	}
}
