// Package deploystack infers application and tool evidence from selected build
// inputs. It does not execute commands, enumerate the project or emit telemetry.
package deploystack

import (
	"cmp"
	"encoding/json"
	"io/fs"
	"slices"
	"strconv"
)

// Input describes one Dockerfile build. Supply an os.Root.FS() confined to
// the build context and its effective ignore patterns. Leave Context nil if
// eligibility is unknown. Commands are effective argv after any overrides.
type Input struct {
	Dockerfile []byte
	Target     string
	BuildArgs  map[string]string // Effective build argument overrides.
	Context    fs.FS
	Excludes   []string
	Processes  [][]string
	Release    []string
}

// Only this closed vocabulary crosses the analysis boundary. No command,
// path, image name, package string or diagnostic belongs in the result.
type prediction struct {
	Language   string `json:"language"`
	Confidence string `json:"confidence"`
	Runtime    string `json:"runtime"`
	Major      uint8  `json:"runtime_major,omitempty"`
	strength   int
}

type summary struct {
	Schema   int    `json:"schema"`
	Rules    int    `json:"rules"`
	Source   string `json:"source"`
	Analysis string `json:"analysis"`
	prediction
	Base       string   `json:"base,omitempty"`
	Workload   string   `json:"workload,omitempty"`
	Frameworks []string `json:"frameworks,omitempty"`
	Evidence   []string `json:"evidence,omitempty"`
	Tools      []tool   `json:"tools,omitempty"`
	Flags      []string `json:"flags,omitempty"`
	Reasons    []string `json:"reasons,omitempty"`
}

type tool struct {
	ID          string `json:"id"`
	Phase       string `json:"phase"`
	Action      string `json:"action"`
	Conditional bool   `json:"conditional,omitempty"`
}

type analysis struct {
	summary
	files     files
	steps     int
	bytesLeft int
	base      prediction
}

const maxSummary = 2048

// Analyze returns one compact versioned JSON summary, including on incomplete
// inputs. The caller decides whether analysis is appropriate for this build.
func Analyze(in Input) string {
	a := &analysis{
		steps: 2048, bytesLeft: 1 << 20,
		summary: summary{
			Schema: 1, Rules: 5, Source: "dockerfile", Analysis: "complete",
			prediction: prediction{Language: "unknown", Runtime: "unknown", Confidence: "unknown"},
		},
	}
	a.files.init(a, in)
	dockerfile(a, in)

	return a.encode()
}

func add(values *[]string, value string) {
	if !slices.Contains(*values, value) {
		*values = append(*values, value)
	}
}

func (a *analysis) partial(reason string) {
	if a.Analysis == "complete" {
		a.Analysis = "partial"
	}
	add(&a.Reasons, reason)
}

func (a *analysis) step() bool {
	if a.steps <= 0 {
		a.partial("limit")
		return false
	}
	a.steps--

	return true
}

// Repeated commands can parse the same cached file many times. Budget
// parsing separately from raw reads and traversal steps.
func (a *analysis) consume(n int) bool {
	if n > a.bytesLeft {
		a.partial("limit")
		return false
	}
	a.bytesLeft -= n

	return true
}

func (a *analysis) observe(t tool) {
	if slices.Contains(a.Tools, t) {
		return
	}
	a.Tools = append(a.Tools, t)
	if len(a.Tools) > 16 {
		a.trimTool()
	}
}

// Prefer runtime observations over build helpers at either output limit.
func (a *analysis) trimTool() {
	a.partial("truncated")
	// Prefer a distinct tool over a second sighting of the same command.
	// Never turn a declaration into evidence of use, or combine phases.
	drop, lowest := 0, 100
	for i, t := range a.Tools {
		rank := 2
		switch t.Phase {
		case "startup", "release":
			rank = 6
		case "final_stage", "project", "healthcheck":
			rank = 4
		}
		for j, other := range a.Tools {
			if i == j || t.ID != other.ID {
				continue
			}
			if t.Conditional && !other.Conditional && other.Action == t.Action && other.Phase == t.Phase {
				rank = 0
				break
			}
			if t.Phase == "build" && other.Phase != "build" {
				rank = 1
			}
		}
		// Every shell-form RUN contributes an implicit shell. Reserve
		// scarce space for the actual command inside it.
		if t.ID == "sh" && t.Action == "invoke" && (t.Phase == "build" || t.Phase == "final_stage") {
			rank = 0
		}
		if rank <= lowest {
			drop, lowest = i, rank
		}
	}
	a.Tools = slices.Delete(a.Tools, drop, drop+1)
}

func (a *analysis) infer(lang, runtime string, strength int) {
	if strength < a.strength {
		return
	}
	if strength == a.strength {
		if a.Language != lang {
			a.Language = "mixed"
			a.Confidence = "low"
		}
		if a.Runtime != runtime {
			a.Runtime = "unknown"
			a.Major = 0
		}

		return
	}
	if a.Runtime != runtime {
		a.Major = 0
	}
	a.Language, a.Runtime, a.strength = lang, runtime, strength
	a.Confidence = []string{"unknown", "low", "medium", "high"}[strength]
	if lang == "unknown" {
		a.Confidence = "unknown"
	}
}

func (a *analysis) encode() string {
	slices.SortFunc(a.Tools, func(x, y tool) int {
		return cmp.Or(cmp.Compare(x.ID, y.ID), cmp.Compare(x.Phase, y.Phase), cmp.Compare(x.Action, y.Action), cmp.Compare(strconv.FormatBool(x.Conditional), strconv.FormatBool(y.Conditional)))
	})
	slices.Sort(a.Frameworks)
	if len(a.Frameworks) > 4 {
		a.Frameworks = a.Frameworks[:4]
		a.partial("truncated")
	}
	slices.Sort(a.Flags)
	slices.Sort(a.Evidence)
	for {
		slices.Sort(a.Reasons)
		b, err := json.Marshal(a.summary)
		if err != nil {
			return ""
		}
		// The fixed catalog fits even with every non-tool field populated.
		if len(b) <= maxSummary {
			return string(b)
		}
		if len(a.Tools) == 0 {
			return ""
		}
		a.trimTool()
	}
}

// All selected processes have equal weight, even if one has a stronger
// manifest. A shared runtime can still be identified for a mixed project.
func combine(x, y prediction) prediction {
	if x.strength >= 2 && y.strength >= 2 {
		if x.Runtime != y.Runtime {
			x.Runtime, y.Runtime = "unknown", "unknown"
			x.Major, y.Major = 0, 0
		}
		if x.Language != y.Language {
			switch {
			case x.Language == "unknown":
				x = y
			case y.Language != "unknown":
				x.Language, x.strength = "mixed", 3
			}
			x.Confidence = "low"

			return x
		}
	}
	if x.Language == "" || y.strength > x.strength {
		return y
	}

	return x
}
