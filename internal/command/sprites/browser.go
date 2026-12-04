package sprites

import (
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/skratchdot/open-golang/open"
)

// A program in a sprite asks for a URL to be opened in the local browser by
// writing this OSC sequence to its terminal, as the sprite's xdg-open and
// BROWSER do: ESC ] 9999;browser-open;<url>[;<ports>] terminated by BEL or
// ESC \. The ports, if given, are a comma-separated list.
const browserOpenPrefix = "9999;browser-open;"

// maxOSCLength bounds how much of an OSC sequence is buffered.
const maxOSCLength = 4096

// openBrowserURL opens a URL in the local browser. Tests replace it.
var openBrowserURL = open.Start

// browserMonitor watches a TTY session's output for browser-open requests.
// It only observes: the output reaches the terminal unchanged, and terminals
// ignore OSC sequences they do not know.
type browserMonitor struct {
	// notify tells the user about a URL being opened or refused.
	notify func(msg string)

	mu         sync.Mutex
	state      oscState
	buf        []byte
	quietUntil time.Time
}

type oscState int

const (
	oscNone oscState = iota
	oscEscape
	oscBody
	oscBodyEscape
)

func newBrowserMonitor(notify func(string)) *browserMonitor {
	return &browserMonitor{notify: notify}
}

// quiet ignores requests for d. A reattach without an output offset replays
// the session's recent screen, which may hold requests already handled.
func (m *browserMonitor) quiet(d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.quietUntil = time.Now().Add(d)
}

func (m *browserMonitor) Write(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, b := range p {
		m.scan(b)
	}

	return len(p), nil
}

func (m *browserMonitor) scan(b byte) {
	switch m.state {
	case oscNone:
		if b == 0x1b {
			m.state = oscEscape
		}
	case oscEscape:
		switch b {
		case ']':
			m.state = oscBody
			m.buf = m.buf[:0]
		case 0x1b:
		default:
			m.state = oscNone
		}
	case oscBody:
		switch b {
		case 0x07:
			m.finish()
		case 0x1b:
			m.state = oscBodyEscape
		default:
			m.buf = append(m.buf, b)

			// Give up early on any other OSC, and on one too long to be ours.
			n := min(len(m.buf), len(browserOpenPrefix))
			if string(m.buf[:n]) != browserOpenPrefix[:n] || len(m.buf) > maxOSCLength {
				m.state = oscNone
			}
		}
	case oscBodyEscape:
		if b == '\\' {
			m.finish()
			return
		}

		// An escape inside the sequence ends it unfinished, and may start
		// another.
		m.state = oscEscape
		m.scan(b)
	}
}

func (m *browserMonitor) finish() {
	m.state = oscNone

	body := string(m.buf)
	if !strings.HasPrefix(body, browserOpenPrefix) || time.Now().Before(m.quietUntil) {
		return
	}

	m.request(browserURL(strings.TrimPrefix(body, browserOpenPrefix)))
}

// browserURL takes the URL from a browser-open request, dropping the list of
// ports that may follow it.
func browserURL(rest string) string {
	if i := strings.LastIndexByte(rest, ';'); i >= 0 && isPortList(rest[i+1:]) {
		return rest[:i]
	}

	return rest
}

func isPortList(s string) bool {
	for _, r := range s {
		if (r < '0' || r > '9') && r != ',' && r != ' ' {
			return false
		}
	}

	return true
}

// request opens raw when it is an http or https URL. Anything else, such as
// a file path or a custom scheme, could run a local program or open a local
// file, so it is refused.
func (m *browserMonitor) request(raw string) {
	shown := printableURL(raw)

	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || shown != raw {
		m.notify(fmt.Sprintf("Not opening %q from the sprite in your browser: only http and https URLs are opened.", shown))
		return
	}

	m.notify(fmt.Sprintf("Opening %s in your browser", raw))

	go func() {
		if err := openBrowserURL(raw); err != nil {
			m.notify(fmt.Sprintf("Failed to open the browser: %v", err))
		}
	}()
}

// printableURL drops control characters, so a URL can be shown without
// affecting the terminal.
func printableURL(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return -1
		}

		return r
	}, s)
}
