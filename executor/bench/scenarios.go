package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// Suites.
const (
	suiteThroughput = "throughput"
	suiteLatency    = "latency"
)

// Scenario is one workload: a fixed request body sent over and over.
//
// Throughput scenarios keep Clients requests in flight (closed loop) for
// Warmup + Duration and measure only what completes after the warmup.
// Latency scenarios send Reps requests one after another, after one
// unmeasured warmup request, on an otherwise idle executor.
type Scenario struct {
	Name  string // "<suite>/<workload>/<level>", unique
	Suite string
	// Workload and Level are Name's parts, for the Markdown tables.
	Workload string
	Level    string
	Desc     string

	body     request
	expected [][]*string // per set, per case: expected stdio output (nil: only check the status)

	Clients  int
	Warmup   time.Duration
	Duration time.Duration
	Reps     int
}

func (s *Scenario) cases() int {
	n := 0
	for _, set := range s.expected {
		n += len(set)
	}
	return n
}

// Request body types (see docs/API.md).

type request struct {
	Version    string    `json:"version"`
	Submission string    `json:"submission"`
	StdioSets  []testSet `json:"stdio_sets,omitempty"`
	UnitSets   []testSet `json:"unit_sets,omitempty"`
}

type testSet struct {
	IsolationLevel string     `json:"isolation_level"`
	Limit          *limit     `json:"limit,omitempty"`
	Files          []fileRef  `json:"files,omitempty"`
	Cases          []testCase `json:"cases"`
}

type testCase struct {
	Input  *string `json:"input,omitempty"`
	Script string  `json:"script,omitempty"`
	Limit  *limit  `json:"limit,omitempty"`
}

type limit struct {
	Time       *timeLimit `json:"time,omitempty"`
	OutputSize int64      `json:"output_size,omitempty"`
}

type timeLimit struct {
	CPU float64 `json:"cpu"`
}

type fileRef struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Base64 string `json:"base64"`
}

func cpuLimit(seconds float64) *limit { return &limit{Time: &timeLimit{CPU: seconds}} }

// Programs.

// twoSum is the "simple" stdio program: a dictionary-based two-sum.
const twoSum = `n, target = map(int, input().split())
nums = list(map(int, input().split()))
seen = {}
for i, x in enumerate(nums):
    if target - x in seen:
        print(seen[target - x], i)
        break
    seen[x] = i
`

// twoSumUnit is the "simple" unit-test submission.
const twoSumUnit = `def two_sum(nums, target):
    seen = {}
    for i, x in enumerate(nums):
        if target - x in seen:
            return [seen[target - x], i]
        seen[x] = i
`

// torchProg is the "complex" stdio program: a small torch training loop.
const torchProg = `import torch
torch.manual_seed(int(input()))
x = torch.linspace(-1, 1, 64).unsqueeze(1)
y = 3 * x + 1
model = torch.nn.Linear(1, 1)
opt = torch.optim.SGD(model.parameters(), lr=0.5)
for _ in range(100):
    opt.zero_grad()
    loss = torch.nn.functional.mse_loss(model(x), y)
    loss.backward()
    opt.step()
print(round(model.weight.item(), 1))
`

// torchUnit is the "complex" unit-test submission.
const torchUnit = `import torch
def fit(seed):
    torch.manual_seed(seed)
    x = torch.linspace(-1, 1, 64).unsqueeze(1)
    y = 3 * x + 1
    model = torch.nn.Linear(1, 1)
    opt = torch.optim.SGD(model.parameters(), lr=0.5)
    for _ in range(100):
        opt.zero_grad()
        torch.nn.functional.mse_loss(model(x), y).backward()
        opt.step()
    return round(model.weight.item(), 1)
`

const addProg = "a, b = map(int, input().split())\nprint(a + b)\n"

const addUnit = "def add(a, b):\n    return a + b\n"

// twoSumCase returns the stdin of simple stdio case i and the output twoSum
// prints for it.
func twoSumCase(i int) (string, string) {
	nums := []int{1 + i, 5, 9, 2, 14, 3 + 2*i, 8, 20}
	target := nums[0] + nums[5]
	strs := make([]string, len(nums))
	for j, x := range nums {
		strs[j] = fmt.Sprint(x)
	}
	input := fmt.Sprintf("%d %d\n%s\n", len(nums), target, strings.Join(strs, " "))
	// The same algorithm as twoSum.
	seen := map[int]int{}
	for j, x := range nums {
		if k, ok := seen[target-x]; ok {
			return input, fmt.Sprintf("%d %d\n", k, j)
		}
		seen[x] = j
	}
	return input, ""
}

func addCase(i int) (string, string) {
	return fmt.Sprintf("%d %d\n", i, 2*i+1), fmt.Sprintf("%d\n", 3*i+1)
}

func ptr[T any](v T) *T { return &v }

// stdioSet builds a stdio set of n cases from gen (stdin, expected output).
func stdioSet(level string, n int, gen func(int) (string, string)) (testSet, []*string) {
	set := testSet{IsolationLevel: level}
	var expected []*string
	for i := range n {
		in, out := gen(i)
		set.Cases = append(set.Cases, testCase{Input: ptr(in)})
		expected = append(expected, ptr(out))
	}
	return set, expected
}

// unitSet builds a unit set of n cases from gen (test script).
func unitSet(level string, n int, gen func(int) string) (testSet, []*string) {
	set := testSet{IsolationLevel: level}
	for i := range n {
		set.Cases = append(set.Cases, testCase{Script: gen(i)})
	}
	return set, make([]*string, n)
}

var (
	stdioLevels = []string{"medium", "high", "extra_high"}
	unitLevels  = []string{"low", "medium", "high", "extra_high"}
)

// scenarios returns every scenario, in the order they run.
func scenarios(version string) []*Scenario {
	var all []*Scenario
	add := func(s *Scenario) {
		s.body.Version = version
		s.Name = s.Suite + "/" + s.Workload + "/" + s.Level
		all = append(all, s)
	}

	// Throughput: the matrix in docs/FORK_SERVER.md § Performance.
	for _, mode := range []string{"stdio", "unit"} {
		levels := stdioLevels
		if mode == "unit" {
			levels = unitLevels
		}
		for _, kind := range []string{"simple", "complex"} {
			for _, level := range levels {
				s := &Scenario{
					Suite:    suiteThroughput,
					Workload: kind + "-" + mode,
					Level:    level,
					Clients:  32,
					Warmup:   2 * time.Second,
					Duration: 10 * time.Second,
				}
				var set testSet
				var exp []*string
				switch kind + "-" + mode {
				case "simple-stdio":
					s.Desc = "two-sum, 10 cases per request, 32 clients"
					s.body.Submission = twoSum
					set, exp = stdioSet(level, 10, twoSumCase)
				case "simple-unit":
					s.Desc = "two-sum, 10 tests per request, 32 clients"
					s.body.Submission = twoSumUnit
					set, exp = unitSet(level, 10, func(i int) string {
						return fmt.Sprintf("assert submission.two_sum([2, 7, 11, 15], 9) == [0, 1]\n"+
							"assert submission.two_sum([3, %d], %d) == [0, 1]", i, i+3)
					})
				case "complex-stdio":
					s.Desc = "torch training loop, 5 cases per request, 8 clients"
					s.body.Submission = torchProg
					set, exp = stdioSet(level, 5, func(i int) (string, string) {
						return fmt.Sprintf("%d\n", i), "3.0\n"
					})
				case "complex-unit":
					s.Desc = "torch training loop, 5 tests per request, 8 clients"
					s.body.Submission = torchUnit
					set, exp = unitSet(level, 5, func(i int) string {
						return fmt.Sprintf("assert submission.fit(%d) == 3.0", i)
					})
				}
				if kind == "complex" {
					s.Clients = 8
					s.Warmup = 5 * time.Second
					s.Duration = 20 * time.Second
					set.Limit = cpuLimit(15)
					for i := range set.Cases {
						set.Cases[i].Limit = cpuLimit(10)
					}
				}
				if mode == "stdio" {
					s.body.StdioSets = []testSet{set}
				} else {
					s.body.UnitSets = []testSet{set}
				}
				s.expected = [][]*string{exp}
				add(s)
			}
		}
	}

	// Latency: one request at a time on an idle executor.

	// One trivial case: the fixed cost of a request at each level.
	for _, level := range stdioLevels {
		set, exp := stdioSet(level, 1, addCase)
		add(&Scenario{
			Suite: suiteLatency, Workload: "single-stdio", Level: level, Reps: 20,
			Desc: "1 trivial stdio case",
			body: request{Submission: addProg, StdioSets: []testSet{set}}, expected: [][]*string{exp},
		})
	}
	for _, level := range unitLevels {
		set, exp := unitSet(level, 1, func(int) string { return "assert submission.add(1, 2) == 3" })
		add(&Scenario{
			Suite: suiteLatency, Workload: "single-unit", Level: level, Reps: 20,
			Desc: "1 trivial unit test",
			body: request{Submission: addUnit, UnitSets: []testSet{set}}, expected: [][]*string{exp},
		})
	}

	// Importing a package in a new interpreter (docs/API.md § Limits). The
	// case's CPU time includes starting the interpreter (~0.01 s).
	for _, pkg := range []string{"numpy", "scipy", "pandas", "cv2", "sklearn", "torch", "torchvision"} {
		set, exp := stdioSet("extra_high", 1, addCase)
		add(&Scenario{
			Suite: suiteLatency, Workload: "import-" + pkg, Level: "extra_high", Reps: 5,
			Desc:     "1 case importing " + pkg,
			body:     request{Submission: "import " + pkg + "\n" + addProg, StdioSets: []testSet{set}},
			expected: [][]*string{exp},
		})
	}

	// A medium batch of 64 cases whose code imports a package (docs/API.md
	// § medium pre-import).
	for _, pkg := range []string{"numpy", "pandas", "sklearn", "torch"} {
		set, exp := stdioSet("medium", 64, addCase)
		add(&Scenario{
			Suite: suiteLatency, Workload: "import-" + pkg + "-64", Level: "medium", Reps: 5,
			Desc:     "64 cases importing " + pkg,
			body:     request{Submission: "import " + pkg + "\n" + addProg, StdioSets: []testSet{set}},
			expected: [][]*string{exp},
		})
	}

	// Many trivial cases (docker/README.md § tmpfs mounts).
	{
		set, exp := stdioSet("high", 256, addCase)
		add(&Scenario{
			Suite: suiteLatency, Workload: "trivial-256", Level: "high", Reps: 5,
			Desc: "256 trivial cases",
			body: request{Submission: addProg, StdioSets: []testSet{set}}, expected: [][]*string{exp},
		})
	}
	{
		s := &Scenario{
			Suite: suiteLatency, Workload: "trivial-4x256", Level: "medium", Reps: 5,
			Desc: "4 sets of 256 trivial cases",
			body: request{Submission: addProg},
		}
		for range 4 {
			set, exp := stdioSet("medium", 256, addCase)
			s.body.StdioSets = append(s.body.StdioSets, set)
			s.expected = append(s.expected, exp)
		}
		add(s)
	}
	{
		set, exp := stdioSet("high", 64, func(int) (string, string) { return "", "ok\n" })
		for i := range set.Cases {
			set.Cases[i].Limit = &limit{OutputSize: 8 << 20}
		}
		add(&Scenario{
			Suite: suiteLatency, Workload: "write-5mib-64", Level: "high", Reps: 5,
			Desc: "64 cases writing 5 MiB to /tmp",
			body: request{
				Submission: "with open('/tmp/out', 'wb') as f:\n    f.write(bytes(5 << 20))\nprint('ok')\n",
				StdioSets:  []testSet{set},
			},
			expected: [][]*string{exp},
		})
	}

	// Input file mounts (README § Input file modes): the same 64-case batch
	// with and without 32 input files per case.
	{
		set, exp := stdioSet("medium", 64, addCase)
		add(&Scenario{
			Suite: suiteLatency, Workload: "trivial-64", Level: "medium", Reps: 10,
			Desc: "64 trivial cases",
			body: request{Submission: addProg, StdioSets: []testSet{set}}, expected: [][]*string{exp},
		})
	}
	{
		set, exp := stdioSet("medium", 64, addCase)
		for i := range 32 {
			data := []byte(fmt.Sprintf("input file %d\n", i))
			sum := sha256.Sum256(data)
			set.Files = append(set.Files, fileRef{
				Path:   fmt.Sprintf("f%02d.txt", i),
				SHA256: hex.EncodeToString(sum[:]),
				Base64: base64.StdEncoding.EncodeToString(data),
			})
		}
		add(&Scenario{
			Suite: suiteLatency, Workload: "files-64x32", Level: "medium", Reps: 10,
			Desc: "64 trivial cases, 32 input files each",
			body: request{Submission: addProg, StdioSets: []testSet{set}}, expected: [][]*string{exp},
		})
	}
	return all
}
