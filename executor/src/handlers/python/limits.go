package python

import (
	"fmt"

	"github.com/Oudwins/zog"
	"github.com/Oudwins/zog/zconst"
)

// Case limits in medium isolation.
//
// isolate applies a medium batch's set limit to the whole sandbox, as hard
// rlimits. The batch runner then applies each case's memory, output size,
// open files and processes limits to the case's process with setrlimit, which
// can't raise a hard limit. So in medium isolation:
//
//   - a case limit the request leaves out defaults to the case default,
//     capped at what the set limit allows;
//   - an explicit case limit above that is rejected;
//   - the set's processes limit must also cover the runner plus every case of
//     a batch, because RLIMIT_NPROC counts all processes of the sandbox user.
//
// Other levels use only one of the two limits (high: the case's; low: the
// set's), so case limits just get their defaults.

// rlimitField is a limit field the batch runner applies with setrlimit.
type rlimitField struct {
	key  string // JSON key
	name string // in messages
	get  func(*ExecLimit) *int
	// reserved is how much of the set limit the runner keeps for itself: each
	// case inherits the runner's selector file descriptor (see runBatch).
	reserved int
}

var rlimitFields = []rlimitField{
	{"memory", "memory", func(l *ExecLimit) *int { return &l.Memory }, 0},
	{"processes", "processes", func(l *ExecLimit) *int { return &l.Processes }, 0},
	{"open_files", "open files", func(l *ExecLimit) *int { return &l.OpenFiles }, 1},
	{"output_size", "output size", func(l *ExecLimit) *int { return &l.OutputSize }, 0},
}

// finishLimits fills in the case limit fields the request left out (0 after
// parsing, see limitSchema) and checks the medium isolation rules above. It
// returns the validation issues, if any.
func (d *ExecData) finishLimits() zog.ZogIssueList {
	var issues zog.ZogIssueList
	for i := range d.StdioSets {
		set := &d.StdioSets[i]
		cases := make([]*ExecLimit, len(set.Cases))
		for j := range set.Cases {
			cases[j] = &set.Cases[j].Limit
		}
		issues = append(issues, finishSetLimits("stdio", []string{"stdio_sets", fmt.Sprintf("[%d]", i)}, set.IsolationLevel == "medium",
			set.Limit, cases, Config.Limit.Stdio.Default.Isolated)...)
	}
	for i := range d.UnitSets {
		set := &d.UnitSets[i]
		cases := make([]*ExecLimit, len(set.Cases))
		for j := range set.Cases {
			cases[j] = &set.Cases[j].Limit
		}
		issues = append(issues, finishSetLimits("unit", []string{"unit_sets", fmt.Sprintf("[%d]", i)}, set.IsolationLevel == "medium",
			set.Limit, cases, Config.Limit.Unit.Default.Isolated)...)
	}
	return issues
}

// finishSetLimits does finishLimits for one set. setPath is the set's issue
// path, e.g. {"stdio_sets", "[0]"}.
func finishSetLimits(kind string, setPath []string, medium bool, setLimit ExecLimit, cases []*ExecLimit, df ExecLimit) zog.ZogIssueList {
	var issues zog.ZogIssueList
	issue := func(message string, path ...string) {
		issues = append(issues, &zog.ZogIssue{
			Code:    zconst.IssueCodeCustom,
			Path:    append(append([]string{}, setPath...), path...),
			Message: message,
		})
	}

	if !medium {
		for _, c := range cases {
			for _, f := range rlimitFields {
				if v := f.get(c); *v == 0 {
					*v = *f.get(&df)
				}
			}
		}
		return nil
	}

	if len(cases) == 0 {
		return nil
	}
	if need := min(len(cases), Config.BatchSize) + 1; setLimit.Processes < need {
		issue(fmt.Sprintf("%s set processes limit must be at least %d in medium isolation (the batch runner plus one process per case of a batch)", kind, need),
			"limit", "processes")
	}
	for _, f := range rlimitFields {
		allowed := *f.get(&setLimit) - f.reserved
		if allowed < 1 {
			issue(fmt.Sprintf("%s set %s limit must be at least %d in medium isolation", kind, f.name, f.reserved+1), "limit", f.key)
			continue
		}
		for j, c := range cases {
			v := f.get(c)
			switch {
			case *v == 0:
				*v = min(*f.get(&df), allowed)
			case *v > allowed:
				bound := fmt.Sprintf("the set's %s limit", f.name)
				if f.reserved > 0 {
					bound += fmt.Sprintf(" minus %d for the batch runner", f.reserved)
				}
				issue(fmt.Sprintf("%s case %s limit must be at most %d in medium isolation (%s)", kind, f.name, allowed, bound),
					"cases", fmt.Sprintf("[%d]", j), "limit", f.key)
			}
		}
	}
	return issues
}
