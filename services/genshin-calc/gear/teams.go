package gear

import (
	"fmt"
	"math"
	"strings"

	"github.com/bernard0331/personal-site/services/genshin-calc/coarse"
)

// Gearing many teams at once, and the joint allocation for the teams a
// breakdown chooses (step 2 of docs/real-artifacts-plan.md). Every stage
// sends all teams' simulations as one batch, so the workers run them side by
// side.

// Runner simulates jobs (the seeded simulator) and returns results by job ID.
type Runner func(jobs []coarse.Job, seed int64) (map[string]coarse.Result, error)

// TeamInput is one team to gear: its config (with whatever artifacts it has;
// they are the first round's reference) and its characters.
type TeamInput struct {
	ID     string
	Config string
	Chars  []Character
}

// GearedTeam is a team geared on its own, as if it had the whole inventory.
type GearedTeam struct {
	TeamInput
	Geared      string  // the config on the chosen pieces
	DPS         float64 // checked, energy on
	Waits       float64 // the most any member waits beyond its least (s per fight)
	Assignments []Assignment
	Measured    []Measured // from the round the answer came from
	Builds      [][]Build  // each member's candidate builds in that round
	Check       coarse.Result
}

// Settings for GearTeams and Joint.
type Settings struct {
	Iterations      int // stat and layout measurements (default 1000)
	ERIterations    int // ER sweeps (default 300)
	CheckIterations int // checks (default 1000)
	Rounds          int // measure-allocate rounds (default 2)
	KeepBuilds      int // builds per member for the choice (default 60)
	Seed            int64
}

func (s Settings) withDefaults() Settings {
	if s.Iterations <= 0 {
		s.Iterations = 1000
	}
	if s.ERIterations <= 0 {
		s.ERIterations = 300
	}
	if s.CheckIterations <= 0 {
		s.CheckIterations = 1000
	}
	if s.Rounds <= 0 {
		s.Rounds = 2
	}
	if s.KeepBuilds <= 0 {
		s.KeepBuilds = 60
	}
	if s.Seed == 0 {
		s.Seed = 1
	}
	return s
}

// batch runs every team's jobs as one batch, each team's IDs prefixed
// "t<i>/", and splits the results back by team.
func batch(run Runner, perTeam [][]coarse.Job, seed int64) ([]map[string]coarse.Result, error) {
	var all []coarse.Job
	for i, js := range perTeam {
		for _, j := range js {
			j.ID = fmt.Sprintf("t%d/%s", i, j.ID)
			all = append(all, j)
		}
	}
	res, err := run(all, seed)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]coarse.Result, len(perTeam))
	for i := range out {
		out[i] = map[string]coarse.Result{}
	}
	for id, r := range res {
		var i int
		var rest string
		if n, _ := fmt.Sscanf(id, "t%d/", &i); n != 1 || i < 0 || i >= len(out) {
			continue
		}
		rest = id[strings.Index(id, "/")+1:]
		r.ID = rest
		out[i][rest] = r
	}
	return out, nil
}

// GearTeams gears each team on its own from the whole pool: rounds of
// measuring at the current build, allocating, choosing whole builds and
// checking, keeping each team's best checked answer. progress, when set,
// hears each stage's name.
func GearTeams(teams []TeamInput, pool []Piece, run Runner, alloc *Allocator, set Settings, progress func(string)) ([]GearedTeam, error) {
	set = set.withDefaults()
	say := func(f string, a ...any) {
		if progress != nil {
			progress(fmt.Sprintf(f, a...))
		}
	}
	out := make([]GearedTeam, len(teams))
	base := make([]string, len(teams))
	extra := make([]map[string]float64, len(teams))
	for i, t := range teams {
		out[i] = GearedTeam{TeamInput: t, DPS: math.Inf(-1), Waits: math.Inf(1)}
		base[i] = t.Config
		extra[i] = map[string]float64{}
	}
	for r := 1; r <= set.Rounds; r++ {
		say("round %d: measuring %d teams", r, len(teams))
		plans := make([]*Plan, len(teams))
		jobs := make([][]coarse.Job, len(teams))
		for i, t := range teams {
			p, err := NewPlan(base[i], t.Chars, set.Iterations, set.ERIterations)
			if err != nil {
				return nil, fmt.Errorf("team %s: %w", t.ID, err)
			}
			plans[i], jobs[i] = p, p.Jobs
		}
		res, err := batch(run, jobs, set.Seed)
		if err != nil {
			return nil, err
		}
		ms := make([][]Measured, len(teams))
		for i, p := range plans {
			if ms[i], err = p.Analyze(res[i]); err != nil {
				return nil, fmt.Errorf("team %s: %w", teams[i].ID, err)
			}
			if jobs[i], err = p.ERChecks(ms[i], set.ERIterations); err != nil {
				return nil, err
			}
		}
		say("round %d: checking each layout's ER floor", r)
		if res, err = batch(run, jobs, set.Seed); err != nil {
			return nil, err
		}
		say("round %d: allocating", r)
		geared := make([]string, len(teams))
		allocs := make([]*Allocation, len(teams))
		builds := make([][][]Build, len(teams))
		for i, p := range plans {
			p.ApplyERChecks(ms[i], res[i])
			ws := make([]Wearer, len(ms[i]))
			for c, m := range ms[i] {
				ws[c] = Wearer{Measured: m, ExtraER: extra[i][m.Char]}
			}
			lin, err := alloc.Allocate(ws, pool, "sum", []float64{ms[i][0].BaseDPS})
			if err != nil {
				return nil, fmt.Errorf("team %s: %w", teams[i].ID, err)
			}
			builds[i] = make([][]Build, len(ws))
			for c := range ws {
				builds[i][c] = append(ws[c].Measured.Builds(pool, ws[c].ExtraER, set.KeepBuilds), lin.Assignments[c].AsBuild(&ws[c].Measured))
			}
			al := lin
			if chosen, err := alloc.Choose(ws, builds[i], "sum", []float64{ms[i][0].BaseDPS}); err == nil {
				al = chosen
			}
			allocs[i] = al
			if geared[i], err = applyGear(teams[i].Config, al.Assignments); err != nil {
				return nil, err
			}
		}
		say("round %d: checking %d teams", r, len(teams))
		chk := make([][]coarse.Job, len(teams))
		for i := range teams {
			chk[i] = []coarse.Job{{ID: "check", Source: "gear", Team: Characters(geared[i]), Config: Options(geared[i], set.CheckIterations, false)}}
		}
		if res, err = batch(run, chk, set.Seed+1_000_000); err != nil {
			return nil, err
		}
		for i := range teams {
			c, ok := res[i]["check"]
			if !ok || c.Error != "" {
				continue
			}
			waits := 0.0
			order := Characters(geared[i])
			for _, m := range ms[i] {
				for k, ch := range order {
					if ch == m.Char && k < len(c.EnergyWaits) {
						over := c.EnergyWaits[k] - m.MinWait
						waits = math.Max(waits, over)
						if over > waitOK {
							extra[i][m.Char] += 10 // the next round asks for more
						}
					}
				}
			}
			better := (waits <= waitOK) != (out[i].Waits <= waitOK)
			if better && waits <= waitOK || !better && c.DPS > out[i].DPS {
				out[i].Geared, out[i].DPS, out[i].Waits = geared[i], c.DPS, waits
				out[i].Assignments, out[i].Measured, out[i].Builds, out[i].Check = allocs[i].Assignments, ms[i], builds[i], c
			}
			base[i] = geared[i]
		}
	}
	for i := range out {
		if out[i].Geared == "" {
			return nil, fmt.Errorf("team %s: no checked answer", teams[i].ID)
		}
	}
	return out, nil
}

// applyGear puts each assignment's pieces into cfg.
func applyGear(cfg string, as []Assignment) (string, error) {
	var err error
	for _, a := range as {
		if cfg, err = WithGear(cfg, a.Char, a.Sets, a.Stats); err != nil {
			return "", err
		}
	}
	return cfg, nil
}

// Joint gives the members of several teams (each already geared on its own)
// pieces together, so no piece is in two teams, and checks the teams by
// simulation. objective is "sum" or "min" (the breakdown's ranking). It
// returns each team's assignments, geared config and check.
func Joint(teams []*GearedTeam, run Runner, alloc *Allocator, objective string, set Settings) ([][]Assignment, []string, []coarse.Result, error) {
	set = set.withDefaults()
	var ws []Wearer
	var builds [][]Build
	teamBase := make([]float64, len(teams))
	for t, g := range teams {
		est := 0.0
		for c, m := range g.Measured {
			ws = append(ws, Wearer{Measured: m, Team: t})
			own := g.Assignments[c].AsBuild(&g.Measured[c])
			builds = append(builds, append(append([]Build(nil), g.Builds[c]...), own))
			est += own.Value
		}
		// Each team's estimate is its checked DPS when every member keeps the
		// build it was given alone.
		teamBase[t] = g.DPS - est
	}
	al, err := alloc.Choose(ws, builds, objective, teamBase)
	if err != nil {
		return nil, nil, nil, err
	}
	per := make([][]Assignment, len(teams))
	for _, a := range al.Assignments {
		per[a.Team] = append(per[a.Team], a)
	}
	cfgs := make([]string, len(teams))
	chk := make([][]coarse.Job, len(teams))
	for t, g := range teams {
		if cfgs[t], err = applyGear(g.Config, per[t]); err != nil {
			return nil, nil, nil, err
		}
		chk[t] = []coarse.Job{{ID: "check", Source: "gear", Team: Characters(cfgs[t]), Config: Options(cfgs[t], set.CheckIterations, false)}}
	}
	res, err := batch(run, chk, set.Seed+2_000_000)
	if err != nil {
		return nil, nil, nil, err
	}
	checks := make([]coarse.Result, len(teams))
	for t := range teams {
		checks[t] = res[t]["check"]
	}
	return per, cfgs, checks, nil
}
