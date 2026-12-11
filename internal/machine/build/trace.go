package build

import (
	"fmt"
	"strings"

	controlapi "github.com/moby/buildkit/api/services/control"
	"google.golang.org/protobuf/proto"
)

// traceRenderer turns BuildKit status updates into plain log lines, like `docker build --progress=plain`:
//
//	#3 [2/4] RUN go build ./...
//	#3 0.512 compiling...
//	#3 DONE 4.2s
type traceRenderer struct {
	// numbers are the step numbers, by vertex digest, in the order steps started.
	numbers map[string]int
	started map[string]bool
	done    map[string]bool
	// partial holds each step's output after its last newline.
	partial map[string]string
	// order is the digests in step order, for flushing partial lines.
	order []string
}

func newTraceRenderer() *traceRenderer {
	return &traceRenderer{
		numbers: map[string]int{},
		started: map[string]bool{},
		done:    map[string]bool{},
		partial: map[string]string{},
	}
}

func (t *traceRenderer) number(digest string) int {
	n, ok := t.numbers[digest]
	if !ok {
		n = len(t.numbers) + 1
		t.numbers[digest] = n
		t.order = append(t.order, digest)
	}
	return n
}

// render decodes one status update and returns the log lines it adds.
func (t *traceRenderer) render(data []byte) ([]string, error) {
	var sr controlapi.StatusResponse
	if err := proto.Unmarshal(data, &sr); err != nil {
		return nil, err
	}

	var lines []string
	for _, v := range sr.Vertexes {
		if v.Started == nil && !v.Cached {
			continue
		}
		n := t.number(v.Digest)
		if !t.started[v.Digest] {
			t.started[v.Digest] = true
			lines = append(lines, fmt.Sprintf("#%d %s", n, v.Name))
		}
		if t.done[v.Digest] {
			continue
		}
		switch {
		case v.Cached:
			t.done[v.Digest] = true
			lines = append(lines, fmt.Sprintf("#%d CACHED", n))
		case v.Error != "":
			t.done[v.Digest] = true
			lines = append(lines, t.flushVertex(v.Digest)...)
			lines = append(lines, fmt.Sprintf("#%d ERROR: %s", n, v.Error))
		case v.Completed != nil:
			t.done[v.Digest] = true
			lines = append(lines, t.flushVertex(v.Digest)...)
			took := v.Completed.AsTime().Sub(v.Started.AsTime()).Seconds()
			lines = append(lines, fmt.Sprintf("#%d DONE %.1fs", n, took))
		}
	}

	for _, l := range sr.Logs {
		n := t.number(l.Vertex)
		text := t.partial[l.Vertex] + string(l.Msg)
		parts := strings.Split(text, "\n")
		t.partial[l.Vertex] = parts[len(parts)-1]
		for _, p := range parts[:len(parts)-1] {
			lines = append(lines, fmt.Sprintf("#%d %s", n, strings.TrimRight(p, "\r")))
		}
	}

	for _, w := range sr.Warnings {
		lines = append(lines, "WARNING: "+string(w.Short))
	}

	return lines, nil
}

func (t *traceRenderer) flushVertex(digest string) []string {
	p := t.partial[digest]
	delete(t.partial, digest)
	if p == "" {
		return nil
	}
	return []string{fmt.Sprintf("#%d %s", t.numbers[digest], strings.TrimRight(p, "\r"))}
}

// flush returns output still waiting for a newline.
func (t *traceRenderer) flush() []string {
	var lines []string
	for _, d := range t.order {
		lines = append(lines, t.flushVertex(d)...)
	}
	return lines
}
