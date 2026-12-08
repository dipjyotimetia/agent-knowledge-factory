// Package telemetry holds the process-local operational counters of the
// factory, in the Prometheus text exposition format.
//
// These counters are not the learning metrics report. They reset when the
// process restarts, they describe this process only, and they are not a record:
// durable figures come from the report in internal/metrics/learning, which is
// computed from stored events and receipts.
//
// Every label has a fixed set of allowed values declared with the instrument.
// A value outside the set is recorded as "other". So a workspace, a customer, a
// user, a run, a gap, a URI or a message can never become a label, whatever a
// caller passes, and the number of time series is bounded by construction.
package telemetry

import (
	"bytes"
	"cmp"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
)

// Other is the label value of anything outside a label's allowed set.
const Other = "other"

// Label is one label of an instrument and the only values it may take.
type Label struct {
	Name    string
	Allowed []string
}

type series struct {
	values []string
	n      uint64
	// sum and buckets are used by histograms.
	sum     float64
	buckets []uint64
}

// instrument is a counter or a histogram.
type instrument struct {
	name, help string
	labels     []Label
	allowed    []map[string]bool
	bounds     []float64 // nil for a counter
	gauge      bool
	mu         sync.Mutex
	series     map[string]*series
}

// Counter is a monotonically increasing count.
type Counter struct{ i *instrument }

// Histogram observes values into fixed buckets.
type Histogram struct{ i *instrument }

// Gauge is a value that can go up or down.
type Gauge struct{ i *instrument }

// Registry holds instruments.
type Registry struct {
	mu          sync.Mutex
	instruments []*instrument
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry { return &Registry{} }

func (r *Registry) add(name, help string, labels []Label, bounds []float64) *instrument {
	i := &instrument{name: name, help: help, labels: labels, bounds: bounds, series: map[string]*series{}}
	for _, l := range labels {
		set := map[string]bool{}
		for _, v := range l.Allowed {
			set[v] = true
		}
		i.allowed = append(i.allowed, set)
	}
	r.mu.Lock()
	r.instruments = append(r.instruments, i)
	r.mu.Unlock()
	return i
}

// NewCounter registers a counter. Its name must end in _total.
func (r *Registry) NewCounter(name, help string, labels ...Label) *Counter {
	if !strings.HasSuffix(name, "_total") {
		panic("telemetry: counter name must end in _total: " + name)
	}
	return &Counter{r.add(name, help, labels, nil)}
}

// NewGauge registers a gauge. Set replaces its value.
func (r *Registry) NewGauge(name, help string, labels ...Label) *Gauge {
	i := r.add(name, help, labels, nil)
	i.gauge = true
	return &Gauge{i}
}

// Set records the current value of the gauge.
func (g *Gauge) Set(v float64, values ...string) {
	if g == nil {
		return
	}
	g.i.mu.Lock()
	defer g.i.mu.Unlock()
	s := g.i.resolve(values)
	s.sum = v
	s.n = 1
}

// NewHistogram registers a histogram with ascending bucket upper bounds.
func (r *Registry) NewHistogram(name, help string, bounds []float64, labels ...Label) *Histogram {
	b := append([]float64(nil), bounds...)
	slices.Sort(b)
	return &Histogram{r.add(name, help, labels, b)}
}

// resolve maps label values to their allowed set and returns the series.
func (i *instrument) resolve(values []string) *series {
	clean := make([]string, len(i.labels))
	for n := range i.labels {
		v := Other
		if n < len(values) && i.allowed[n][values[n]] {
			v = values[n]
		}
		clean[n] = v
	}
	key := strings.Join(clean, "\x00")
	s := i.series[key]
	if s == nil {
		s = &series{values: clean}
		if i.bounds != nil {
			s.buckets = make([]uint64, len(i.bounds))
		}
		i.series[key] = s
	}
	return s
}

// Inc adds one.
func (c *Counter) Inc(values ...string) { c.Add(1, values...) }

// Add adds n, which must not be negative.
func (c *Counter) Add(n uint64, values ...string) {
	if c == nil || n == 0 {
		return
	}
	c.i.mu.Lock()
	defer c.i.mu.Unlock()
	c.i.resolve(values).n += n
}

// Value returns the count of one series. It is for tests.
func (c *Counter) Value(values ...string) uint64 {
	if c == nil {
		return 0
	}
	c.i.mu.Lock()
	defer c.i.mu.Unlock()
	return c.i.resolve(values).n
}

// Observe records one value.
func (h *Histogram) Observe(v float64, values ...string) {
	if h == nil {
		return
	}
	h.i.mu.Lock()
	defer h.i.mu.Unlock()
	s := h.i.resolve(values)
	s.n++
	s.sum += v
	for n, bound := range h.i.bounds {
		if v <= bound {
			s.buckets[n]++
		}
	}
}

// Count returns the number of observations of one series. It is for tests.
func (h *Histogram) Count(values ...string) uint64 {
	if h == nil {
		return 0
	}
	h.i.mu.Lock()
	defer h.i.mu.Unlock()
	return h.i.resolve(values).n
}

// Series returns the label sets currently held, for tests and audits.
func (r *Registry) Series() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out [][]string
	for _, i := range r.instruments {
		i.mu.Lock()
		for _, s := range i.series {
			out = append(out, append([]string{i.name}, s.values...))
		}
		i.mu.Unlock()
	}
	return out
}

// WriteText writes the registry in the Prometheus text format, sorted so the
// output of equal state is equal bytes.
func (r *Registry) WriteText(w io.Writer) error {
	r.mu.Lock()
	instruments := append([]*instrument(nil), r.instruments...)
	r.mu.Unlock()
	slices.SortFunc(instruments, func(a, b *instrument) int { return cmp.Compare(a.name, b.name) })
	for _, i := range instruments {
		if err := i.write(w); err != nil {
			return err
		}
	}
	return nil
}

// write renders the instrument into a buffer under its lock and writes the
// buffer after unlocking, so a slow scraper never blocks Add or Observe.
func (i *instrument) write(w io.Writer) error {
	var buf bytes.Buffer
	i.render(&buf)
	_, err := w.Write(buf.Bytes())
	return err
}

// render formats the instrument. The caller must not hold i.mu.
func (i *instrument) render(buf *bytes.Buffer) {
	i.mu.Lock()
	defer i.mu.Unlock()
	kind := "counter"
	if i.gauge {
		kind = "gauge"
	} else if i.bounds != nil {
		kind = "histogram"
	}
	fmt.Fprintf(buf, "# HELP %s %s\n# TYPE %s %s\n", i.name, i.help, i.name, kind)
	for _, k := range slices.Sorted(maps.Keys(i.series)) {
		s := i.series[k]
		labels := i.labelText(s.values, "")
		if i.gauge {
			fmt.Fprintf(buf, "%s%s %g\n", i.name, labels, s.sum)
			continue
		}
		if i.bounds == nil {
			fmt.Fprintf(buf, "%s%s %d\n", i.name, labels, s.n)
			continue
		}
		for n, bound := range i.bounds {
			fmt.Fprintf(buf, "%s_bucket%s %d\n", i.name, i.labelText(s.values, fmt.Sprintf("le=%q", fmt.Sprint(bound))), s.buckets[n])
		}
		fmt.Fprintf(buf, "%s_bucket%s %d\n%s_sum%s %g\n%s_count%s %d\n", i.name, i.labelText(s.values, `le="+Inf"`), s.n, i.name, labels, s.sum, i.name, labels, s.n)
	}
}

func (i *instrument) labelText(values []string, extra string) string {
	var parts []string
	for n, l := range i.labels {
		parts = append(parts, fmt.Sprintf("%s=%q", l.Name, values[n]))
	}
	if extra != "" {
		parts = append(parts, extra)
	}
	if len(parts) == 0 {
		return ""
	}
	return "{" + strings.Join(parts, ",") + "}"
}
