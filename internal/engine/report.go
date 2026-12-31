package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func itoa(n int) string { return strconv.Itoa(n) }

type words struct {
	file, title, all, staleAll, part, unknown, total, here, cloud, reduced, failed, loose, shared, sent, list string
	why                                                                                                       map[string]string
}

var languages = map[string]words{
	"zh": {file: "核对结果.txt", title: "%s 的照片核对结果", all: "全部到齐：相册里的 %d 张都在这个文件夹里，逐个核对过。",
		staleAll: "上次点到的 %d 张都到了，也都核对过。手机相册在那之后可能又有变化，请点「重新点数」，看看有没有新的。",
		part:     "还没到齐：相册里有 %d 张，到了 %d 张，差 %d 张。", unknown: "没读到手机的相册记录，只能确认手机里存着的文件，不能确认 iCloud 里有没有漏掉的。",
		total: "相册登记", here: "已到并核对", cloud: "只在 iCloud，手机里没有", reduced: "手机里只有缩小版，原图在 iCloud", failed: "没拷成功",
		loose: "相册里没登记、也拷过来的文件", shared: "共享相册里的，没有算进去", sent: "别人在「信息」里发来、还没存进相册的，没有拷", list: "差的是这些",
		why: map[string]string{"cloud": "只在 iCloud", "waiting": "还没拷", "reduced": "只有缩小版", "stat": "手机没给出文件信息", "short": "手机给的内容不完整", "mismatch": "写到硬盘后对不上", "gone": "拷的时候已经不在手机里", "connection": "连接反复中断", "read": "手机读不出来", tooBig: "超过 4 GB，FAT32 格式的盘放不下"}},
	"en": {file: "Check result.txt", title: "Photo check for %s", all: "All here: all %d items in the album are in this folder, each one checked.",
		staleAll: "All %d items from the last count arrived and were checked. The phone's album may have changed since. Count again to see whether anything is new.",
		part:     "Not all here yet: the album has %d items, %d arrived, %d are missing.", unknown: "The phone's album list could not be read. Files stored on the phone were checked, but photos that exist only in iCloud cannot be ruled out.",
		total: "In the album", here: "Arrived and checked", cloud: "Only in iCloud, not on the phone", reduced: "Only a smaller copy on the phone, original in iCloud", failed: "Could not be copied",
		loose: "Files the album does not list, copied too", shared: "In shared albums, not counted", sent: "Sent to you in Messages and never saved, not copied", list: "These are missing",
		why: map[string]string{"cloud": "only in iCloud", "waiting": "not copied yet", "reduced": "smaller copy only", "stat": "phone gave no file details", "short": "phone sent an incomplete file", "mismatch": "did not match after writing to disk", "gone": "no longer on the phone", "connection": "connection kept dropping", "read": "phone could not read it", tooBig: "larger than 4 GB, which a FAT32 drive cannot hold"}},
}

// writeReport saves a plain list of what is missing. The caller holds the lock.
func (e *Engine) writeReport(lang string) (string, error) {
	w, ok := languages[lang]
	if !ok {
		w = languages["en"]
	}
	p := e.plan
	count := map[mark]int{}
	var missing []string
	line := func(when time.Time, name, why string) {
		missing = append(missing, when.Local().Format("2006-01-02 15:04")+"  "+name+"  "+w.why[why])
	}
	for i := range p.photos {
		ph := &p.photos[i]
		m := p.mark(ph)
		count[m]++
		name := ph.OriginalName
		if name == "" {
			name = ph.File
		}
		switch m {
		case cloud:
			line(ph.Taken, name, "cloud")
		case reduced:
			line(ph.Taken, name, "reduced")
		case waiting:
			line(ph.Taken, name, "waiting")
		case failed:
			for _, i := range ph.files {
				if p.items[i].state == failed {
					line(ph.Taken, p.items[i].base, p.items[i].why)
				}
			}
		}
	}
	loose := 0
	for i := range p.items {
		if it := &p.items[i]; it.owner < 0 {
			loose++
			if it.state == failed {
				line(it.when(), it.base, it.why)
			} else if it.state == waiting {
				line(it.when(), it.base, "waiting")
			}
		}
	}
	total := len(p.photos)
	var b strings.Builder
	say := func(format string, args ...any) { fmt.Fprintf(&b, format+"\r\n", args...) }
	b.WriteString("\ufeff")
	say(w.title, e.phone.Name)
	say("%s", time.Now().Format("2006-01-02 15:04"))
	say("")
	switch {
	case !p.known:
		say("%s", w.unknown)
	case len(missing) == 0 && total > 0 && p.stale:
		say(w.staleAll, total)
	case len(missing) == 0 && total > 0:
		say(w.all, total)
	default:
		say(w.part, total, count[arrived], total-count[arrived])
	}
	say("")
	for _, row := range []struct {
		name string
		n    int
	}{{w.total, total}, {w.here, count[arrived]}, {w.cloud, count[cloud]}, {w.reduced, count[reduced]}, {w.failed, count[failed]}, {w.loose, loose}, {w.shared, p.shared}, {w.sent, p.sent}} {
		say("%s: %d", row.name, row.n)
	}
	if len(missing) > 0 {
		say("")
		say("%s:", w.list)
		for _, m := range missing {
			say("%s", m)
		}
	}
	name := filepath.Join(e.root, w.file)
	if err := os.MkdirAll(e.root, 0o755); err != nil {
		return "", err
	}
	return name, os.WriteFile(name, []byte(b.String()), 0o644)
}
