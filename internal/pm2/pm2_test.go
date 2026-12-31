package pm2

import (
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"
)

// fakeDaemon answers like PM2 and records the calls it gets.
func fakeDaemon(t *testing.T) (socket string, calls *[]string) {
	t.Helper()
	socket = filepath.Join(t.TempDir(), "rpc.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	calls = &[]string{}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			parts, err := readFrame(c)
			if err != nil {
				c.Close()
				continue
			}
			var m struct {
				Method string
				Args   json.RawMessage
			}
			_ = json.Unmarshal(parts[0][2:], &m)
			reply := `{"args":[{}]}`
			switch m.Method {
			case "getMonitorData":
				reply = `{"args":[[{"pm_id":0,"name":"api","pid":42,"pm2_env":{"status":"online","restart_time":3,"pm_uptime":1767323045000,"env":{"DB_PASSWORD":"hunter2"}}},
					{"pm_id":1,"name":"pm2-logrotate","pid":43,"pm2_env":{"status":"online","pmx_module":true}},
					{"pm_id":2,"name":"old","pid":0,"pm2_env":{"status":"stopped"}}]]}`
			case "startProcessId":
				reply = `{"error":"process already online","stack":"x"}`
			default:
				*calls = append(*calls, m.Method+string(m.Args))
			}
			_, _ = c.Write(frame([]byte("j:"+reply), parts[1]))
			c.Close()
		}
	}()
	return socket, calls
}

func TestListKeepsNoEnvironment(t *testing.T) {
	socket, _ := fakeDaemon(t)
	apps, err := list(socket)
	if err != nil || len(apps) != 3 {
		t.Fatalf("%v %v", apps, err)
	}
	if want := (App{ID: 0, Name: "api", PID: 42, Status: "online", Restarts: 3, Started: 1767323045000}); apps[0] != want {
		t.Errorf("got %+v", apps[0])
	}
	if b, _ := json.Marshal(apps); strings.Contains(string(b), "hunter2") {
		t.Errorf("an app's environment leaked: %s", b)
	}
}

func TestActions(t *testing.T) {
	socket, calls := fakeDaemon(t)
	for _, a := range []string{"restart", "stop", "delete"} {
		if err := act(socket, a, 0, "api"); err != nil {
			t.Errorf("%s: %v", a, err)
		}
	}
	if got, want := strings.Join(*calls, " "), `restartProcessId[{"id":0}] stopProcessId[0] deleteProcessId[0]`; got != want {
		t.Errorf("calls %s, want %s", got, want)
	}
	*calls = nil
	for _, c := range []struct{ action, name, want string }{
		{"stop", "other", "no app"}, // id 0 went to another app meanwhile
		{"start", "api", "already online"},
		{"kill", "api", "unknown action"},
	} {
		if err := act(socket, c.action, 0, c.name); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %s: %v", c.action, c.name, err)
		}
	}
	if err := act(socket, "delete", 1, "pm2-logrotate"); err == nil {
		t.Error("a PM2 module was deleted")
	}
	if len(*calls) != 0 {
		t.Errorf("calls %v", *calls)
	}
}

func TestReadFrameRejects(t *testing.T) {
	for _, in := range []string{"", "x", "\x21", "\x11\xff\xff\xff\xff", "\x12\x00\x00\x00\x01a"} {
		if _, err := readFrame(strings.NewReader(in)); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestHelperIsConfined(t *testing.T) {
	b, _ := json.Marshal(createBody("img", Daemon{UID: 1000, GID: 1001, Home: "/home/me/.pm2"}, Request{Action: "list"}))
	for _, want := range []string{`"User":"1000:1001"`, `"CapDrop":["ALL"]`, `"NetworkMode":"none"`, `"Source":"/home/me/.pm2"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("missing %s in %s", want, b)
		}
	}
}
