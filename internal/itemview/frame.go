package itemview

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"sync/atomic"

	tea "github.com/charmbracelet/bubbletea"
)

var briefLayouts atomic.Uint64

type briefFrame struct {
	layout uint64
	span
}

// A card's text cannot supply an acknowledgement of its own.
var framePrefix = "\x1b]777;dev-brief;" + rand.Text() + ";"

const frameEnd = "\x1b\\"

func (f briefFrame) mark() string {
	return fmt.Sprintf("%s%d;%d;%d;%d%s", framePrefix, f.layout, f.from, f.to, f.all, frameEnd)
}

// FrameOutput strips the brief's zero-width marker from the renderer's output and acknowledges the
// frame only after its write. A view replaced in Bubble Tea's render buffer never gets acknowledged.
type FrameOutput struct {
	*os.File
	Drawn func(tea.Msg)
}

func (o FrameOutput) Write(p []byte) (int, error) {
	left, rest, ok := bytes.Cut(p, []byte(framePrefix))
	if !ok {
		return o.File.Write(p)
	}
	stamp, right, ok := bytes.Cut(rest, []byte(frameEnd))
	if !ok {
		return o.File.Write(p)
	}
	plain := append(bytes.Clone(left), right...)
	if n, err := o.File.Write(plain); err != nil {
		return n, err
	} else if n != len(plain) {
		return n, io.ErrShortWrite
	}
	var f briefFrame
	if _, err := fmt.Sscanf(string(stamp), "%d;%d;%d;%d", &f.layout, &f.from, &f.to, &f.all); err == nil {
		o.Drawn(f)
	}
	return len(p), nil
}
