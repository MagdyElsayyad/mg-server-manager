package tgbot

// The answers about a server's disk, and the cleanup.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// maxText keeps a message under Telegram's 4096 characters.
const maxText = 3500

const topN = 5

// get asks a server for JSON. An agent from before a route existed answers 404.
func (b *Bot) get(ctx context.Context, server Server, method, path string, body, out any, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	status, answer, err := b.host.Call(ctx, server.ID, method, path, body)
	if err != nil {
		return err
	}
	if status >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		switch {
		case json.Unmarshal(answer, &e) == nil && e.Error != "":
			return errors.New(e.Error)
		case status == http.StatusNotFound:
			return errors.New("its agent is too old for this: update it from the Servers page")
		}
		return fmt.Errorf("it answered HTTP %d", status)
	}
	return json.Unmarshal(answer, out)
}

type storageReport struct {
	Disk struct {
		Total int64 `json:"total"`
		Used  int64 `json:"used"`
	} `json:"disk"`
	Totals struct {
		Images     int64 `json:"images"`
		Volumes    int64 `json:"volumes"`
		Containers int64 `json:"containers"`
		Logs       int64 `json:"logs"`
		BuildCache int64 `json:"buildCache"`
	} `json:"totals"`
	Containers []struct {
		Name string `json:"name"`
		Own  int64  `json:"own"`
		Logs int64  `json:"logs"`
	} `json:"containers"`
	Images []struct {
		Tags       []string `json:"tags"`
		Size       int64    `json:"size"`
		Shared     int64    `json:"shared"`
		Containers int64    `json:"containers"`
	} `json:"images"`
	Volumes []struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
		Refs int64  `json:"refs"`
	} `json:"volumes"`
	Cleanup struct {
		BuildCache int64 `json:"buildCache"`
	} `json:"cleanup"`
}

// untagged is the size of the images that no container uses and that have no tag: what
// the cleanup removes. A tagged one stays, since it may be the way back from an update.
// An image pulled by its digest alone has no tag either.
func (r *storageReport) untagged() (n int64) {
	for _, im := range r.Images {
		named := slices.ContainsFunc(im.Tags, func(t string) bool { return t != "<none>:<none>" })
		if !named && im.Containers == 0 {
			n += max(im.Size-max(im.Shared, 0), 0)
		}
	}
	return n
}

func (r *storageReport) text(server string) string {
	var w strings.Builder
	line := func(format string, a ...any) { fmt.Fprintf(&w, format+"\n", a...) }
	d, t := r.Disk, r.Totals
	if d.Total > 0 {
		// Rounded as the disk alert and the Storage page round it.
		line("💽 %s: %s of %s used (%.0f%%)", server, size(d.Used), size(d.Total), float64(d.Used)*100/float64(d.Total))
	} else {
		line("💽 %s", server)
	}
	line("\nDocker")
	line("• Images: %s", size(t.Images))
	line("• Volumes (data): %s", size(t.Volumes))
	line("• Container logs: %s", size(t.Logs))
	line("• Build cache: %s", size(t.BuildCache))
	line("• Container layers: %s", size(t.Containers))
	if other := d.Used - t.Images - t.Volumes - t.Logs - t.BuildCache - t.Containers; other > 0 {
		line("Other files, if Docker's data is on this disk: about %s", size(other))
	}

	// The API sorts them by what they hold with their image, not by their own data.
	ctrs := slices.Clone(r.Containers)
	slices.SortStableFunc(ctrs, func(a, b struct {
		Name string `json:"name"`
		Own  int64  `json:"own"`
		Logs int64  `json:"logs"`
	}) int {
		return int(min(max(b.Own-a.Own, -1), 1))
	})
	for i, c := range ctrs {
		if i == topN || c.Own < 1<<20 {
			break
		}
		if i == 0 {
			line("\nBiggest containers (data and logs, without the image)")
		}
		if c.Logs >= 100<<20 {
			line("• %s: %s, of it logs %s", c.Name, size(c.Own), size(c.Logs))
		} else {
			line("• %s: %s", c.Name, size(c.Own))
		}
	}
	for i, v := range r.Volumes {
		if i == topN || v.Size < 1<<20 {
			break
		}
		if i == 0 {
			line("\nBiggest volumes")
		}
		unused := ""
		if v.Refs == 0 {
			unused = " (no container uses it)"
		}
		line("• %s: %s%s", short(v.Name), size(v.Size), unused)
	}

	cache, images := r.Cleanup.BuildCache, r.untagged()
	if cache+images > 0 {
		line("\n🧹 Safe to remove: build cache up to %s, untagged images %s.", size(cache), size(images))
		line("Nothing a container uses, no volume and no tagged image is touched.")
	} else {
		line("\nThere is no build cache or untagged image to remove.")
	}
	if t.Logs >= 500<<20 {
		line("Logs are not removed from here. To limit them, set max-size in Docker's log options.")
	}
	return w.String()
}

func (b *Bot) storage(ctx context.Context, set Settings, server Server) {
	b.tell(ctx, set, "sendChatAction", map[string]any{"chat_id": set.Chat, "action": "typing"})
	var r storageReport
	if err := b.get(ctx, server, http.MethodGet, "/docker/storage", nil, &r, 100*time.Second); err != nil {
		b.say(ctx, set, "Could not read the storage of "+server.Name+": "+err.Error(), nil)
		return
	}
	rows := [][]Button{}
	if free := r.Cleanup.BuildCache + r.untagged(); free > 0 {
		rows = append(rows, []Button{{"🧹 Clean up (up to " + size(free) + ")", "c:" + server.ID}})
	}
	rows = append(rows, []Button{{"📁 Largest folders", "f:" + server.ID}})
	b.say(ctx, set, r.text(server.Name), Keyboard(rows...))
}

type folder struct {
	Path     string   `json:"path"`
	Size     int64    `json:"size"`
	Children []folder `json:"children"`
}

func (b *Bot) folders(ctx context.Context, set Settings, server Server) {
	b.say(ctx, set, "Measuring the folders of "+server.Name+". This can take two minutes.", nil)
	var r struct {
		Folders  []folder `json:"folders"`
		TimedOut bool     `json:"timedOut"`
	}
	if err := b.get(ctx, server, http.MethodGet, "/disk/folders", nil, &r, 150*time.Second); err != nil {
		b.say(ctx, set, "Could not measure the folders of "+server.Name+": "+err.Error(), nil)
		return
	}
	var w strings.Builder
	fmt.Fprintf(&w, "📁 Largest folders of %s\n", server.Name)
	bySize := func(a, b folder) int { return int(min(max(b.Size-a.Size, -1), 1)) }
	slices.SortStableFunc(r.Folders, bySize)
	for i, f := range r.Folders {
		if i == 8 || f.Size < 100<<20 {
			break
		}
		fmt.Fprintf(&w, "\n%s: %s\n", f.Path, size(f.Size))
		slices.SortStableFunc(f.Children, bySize)
		for j, c := range f.Children {
			if j == 3 || c.Size < 100<<20 {
				break
			}
			fmt.Fprintf(&w, "   %s: %s\n", c.Path, size(c.Size))
		}
	}
	if r.TimedOut {
		w.WriteString("\nThe scan stopped at its time limit: some folders are larger than shown.\n")
	}
	w.WriteString("\nNothing here is removed from the bot.")
	b.say(ctx, set, w.String(), nil)
}

// clean removes the build cache and the untagged images through POST /docker/prune,
// which every agent has. It removes less than the Storage page's clean up can.
func (b *Bot) clean(ctx context.Context, set Settings, server Server) {
	b.say(ctx, set, "Cleaning up "+server.Name+"…", nil)
	var freed [2]int64
	var failed []string
	for i, what := range []string{"buildcache", "images"} {
		var r struct {
			Reclaimed int64 `json:"reclaimed"`
		}
		if err := b.get(ctx, server, http.MethodPost, "/docker/prune", map[string]string{"what": what}, &r, 6*time.Minute); err != nil {
			failed = append(failed, []string{"Build cache", "Images"}[i]+": "+err.Error())
		}
		freed[i] = r.Reclaimed
	}
	b.host.Record(server.ID, "Removed unused Docker data from the Telegram bot", len(failed) == 0)
	text := fmt.Sprintf("✅ %s: freed %s (build cache %s, images %s).", server.Name, size(freed[0]+freed[1]), size(freed[0]), size(freed[1]))
	if len(failed) > 0 {
		text = fmt.Sprintf("⚠️ %s: freed %s, but not everything worked.\n%s", server.Name, size(freed[0]+freed[1]), strings.Join(failed, "\n"))
	}
	b.say(ctx, set, text, Keyboard([]Button{{"💽 Storage details", "s:" + server.ID}}))
}

func size(n int64) string {
	units := []string{"B", "KB", "MB", "GB", "TB"}
	v, i := float64(max(n, 0)), 0
	for v >= 1024 && i < len(units)-1 {
		v, i = v/1024, i+1
	}
	if i == 0 {
		return fmt.Sprintf("%.0f B", v)
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}

// short keeps the start of an unnamed volume's long name.
func short(s string) string {
	if len(s) == 64 && strings.Trim(s, "0123456789abcdef") == "" {
		return s[:12]
	}
	return s
}

func cut(s string) string {
	r := []rune(s)
	if len(r) <= maxText {
		return s
	}
	return string(r[:maxText]) + "…"
}
