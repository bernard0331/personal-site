package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bernard0331/personal-site/services/genshin-calc/coarse"
	"github.com/bernard0331/personal-site/services/genshin-calc/fanout"
	"github.com/bernard0331/personal-site/services/genshin-calc/gear"
	"github.com/bernard0331/personal-site/services/genshin-calc/good"
	"github.com/bernard0331/personal-site/services/genshin-calc/optimizer"
	"github.com/bernard0331/personal-site/services/genshin-calc/solver"
)

// Runs with the player's own artifacts ("artifacts": "mine";
// docs/real-artifacts-plan.md). After the refined pass on standard
// artifacts:
//
//  1. Contenders: every team a breakdown chose, the best few of each
//     element, and any team within 10% of the weakest chosen one.
//  2. Each contender is geared on its own from the whole inventory
//     (gear.GearTeams, on the fan-out workers).
//  3. Each breakdown chooses its teams again from those real-gear numbers,
//     then gives the chosen teams' members pieces together so none is worn
//     twice (gear.Joint), checks them, and chooses again with the checked
//     numbers until the choice stops changing.

const (
	maxContenders  = 30  // teams geared on their own, at most
	contenderSlack = 0.9 // a team within 10% of the weakest chosen one is a contender
	perElement     = 3   // the best teams of each element are contenders too
	gearRounds     = 3   // choose-allocate rounds per breakdown
	maxInventory   = 3000
)

// inventory turns a snapshot's artifacts into the gear package's pieces (IDs
// are positions in the snapshot's list).
func inventory(arts []goodArtifact) ([]good.Artifact, error) {
	var out []good.Artifact
	for _, a := range arts {
		g := good.Artifact{Set: a.Set, Slot: a.Slot, Rarity: a.Rarity, Level: a.Level, MainStat: a.Main, Location: a.Location}
		for _, s := range a.Subs {
			k, ok1 := s[0].(string)
			v, ok2 := s[1].(float64)
			if !ok1 || !ok2 {
				return nil, errors.New("an artifact's substats are not [key, value] pairs")
			}
			g.Substats = append(g.Substats, good.Substat{Key: k, Value: v})
		}
		out = append(out, g)
	}
	return out, nil
}

// teamKey names a team with its weapons: a refined result's or a view's.
func resultKey(r coarse.Result) string {
	return r.Source + "/" + r.ID + "|" + strings.Join(r.Weapons, ",")
}

func viewKey(v TeamView) string {
	ws := make([]string, len(v.Members))
	for i, m := range v.Members {
		ws[i] = fmt.Sprintf("%s: %s R%d", m.Key, m.Weapon, m.Refinement)
	}
	return v.Source + "/" + v.Rotation + "|" + strings.Join(ws, ",")
}

// gearRunner simulates measurement batches on the workers with the seeded
// simulator, and here (the image has the seeded binary too) whatever the
// workers don't return.
func (e *engine) gearRunner(progress func(done, total int)) gear.Runner {
	return func(jobs []coarse.Job, seed int64) (map[string]coarse.Result, error) {
		out := map[string]coarse.Result{}
		var mu sync.Mutex
		save := func(r coarse.Result) {
			mu.Lock()
			out[r.ID] = r
			mu.Unlock()
		}
		c := *e.fanout
		c.Seed, c.Timeout = seed, 30*time.Minute
		missing, err := c.Run(context.Background(), jobs, fanout.Label("gear"), fanout.Measure, "", save, func(n int) {
			if progress != nil {
				progress(n, len(jobs))
			}
		})
		if len(missing) == 0 {
			return out, nil
		}
		log.Printf("gear: %d of %d simulations here (%v)", len(missing), len(jobs), err)
		bin, berr := coarse.NewBinary(e.sim.Path + "-seeded")
		if berr != nil {
			return nil, fmt.Errorf("%d simulations missing and no seeded simulator here: %w", len(missing), berr)
		}
		bin.Threads, bin.Timeout, bin.MaxMemoryMB = 1, 10*time.Minute, 400
		bin.Args = []string{"-seed", fmt.Sprint(seed)}
		ids := map[string][]string{} // config -> job IDs (coarse.Run simulates a config once)
		var todo []coarse.Job
		for _, j := range missing {
			if len(ids[j.Config]) == 0 {
				todo = append(todo, j)
			}
			ids[j.Config] = append(ids[j.Config], j.ID)
		}
		cfgOf := map[string]string{}
		for _, j := range todo {
			cfgOf[j.ID] = j.Config
		}
		_, rerr := coarse.Run(context.Background(), todo, bin, e.workers, nil, func(r coarse.Result) error {
			for _, id := range ids[cfgOf[r.ID]] {
				r.ID = id
				save(r)
			}
			return nil
		}, nil)
		return out, rerr
	}
}

// layoutConfigs are every rotation's config, for each character's common sets.
func (e *engine) layoutConfigs() []string {
	e.layoutOnce.Do(func() {
		for _, s := range e.sources {
			e.layoutCfgs = append(e.layoutCfgs, s.Config)
		}
	})
	return e.layoutCfgs
}

// gearPass turns a refined result into one on the player's own artifacts.
func (e *engine) gearPass(id string, st *Status, snap Snapshot, refined []coarse.Result, res *Result,
	acc *good.Account, rule *optimizer.Rule) (*Result, error) {

	if e.fanout == nil || e.highs == nil {
		return nil, errors.New("runs with your own artifacts need the simulation workers and HiGHS")
	}
	arts, err := inventory(snap.Inventory)
	if err != nil {
		return nil, err
	}
	pool := gear.Pieces(arts)
	if len(pool) < 5 {
		return nil, errors.New("not enough artifacts to equip a character")
	}

	// 1. Contenders.
	var best []coarse.Result
	for _, r := range coarse.BestPerTeam(refined) {
		best = append(best, r)
	}
	sort.Slice(best, func(i, j int) bool {
		if best[i].DPS != best[j].DPS {
			return best[i].DPS > best[j].DPS
		}
		return resultKey(best[i]) < resultKey(best[j])
	})
	chosen, weakest := map[string]bool{}, math.Inf(1)
	for _, bd := range res.Breakdowns {
		for _, t := range bd.Teams {
			chosen[viewKey(t)] = true
			weakest = math.Min(weakest, t.DPS)
		}
	}
	var contenders []coarse.Result
	taken := map[string]bool{}
	add := func(r coarse.Result) {
		if k := resultKey(r); !taken[k] && len(contenders) < maxContenders {
			taken[k] = true
			contenders = append(contenders, r)
		}
	}
	for _, r := range best {
		if chosen[resultKey(r)] {
			add(r)
		}
	}
	count := map[string]int{}
	for _, r := range best {
		if el := coarse.MainElement(r); count[el] < perElement {
			count[el]++
			add(r)
		}
	}
	for _, r := range best {
		if r.DPS >= contenderSlack*weakest {
			add(r)
		}
	}

	// 2. Gear each contender on its own.
	var inputs []gear.TeamInput
	var kept []coarse.Result
	for _, r := range contenders {
		j, ok := e.confirmJob(r, acc, rule, pass{sim: e.sim, iterations: 1000})
		if !ok {
			continue
		}
		in := gear.TeamInput{ID: resultKey(r), Config: j.Config}
		for _, c := range gear.Characters(j.Config) {
			// Configs may name a character by a short name ("arle").
			ch, ok := e.cat.ResolveCharacter(c)
			if !ok {
				return nil, fmt.Errorf("team %s: unknown character %q", in.ID, c)
			}
			names := append(e.cat.Names(ch.Key), c)
			in.Chars = append(in.Chars, gear.Character{Key: c, Element: ch.Element, Layouts: gear.CommonLayouts(e.layoutConfigs(), names, pool)})
		}
		inputs = append(inputs, in)
		kept = append(kept, r)
	}
	st.State, st.Done, st.Total, st.Cached = "gearing", 0, len(inputs), 0
	e.runs.setStatus(id, st)
	start := time.Now()
	run := e.gearRunner(func(done, total int) { st.Done, st.Total = done, total; e.runs.setStatus(id, st) })
	alloc := &gear.Allocator{Python: e.highs.Python}
	// GEAR_ITERATIONS and GEAR_ROUNDS (0: the gear package's defaults, 500
	// and 2) are for trying cheaper settings on the live workers.
	set := gear.Settings{Iterations: envInt("GEAR_ITERATIONS", 0), Rounds: envInt("GEAR_ROUNDS", 0)}
	log.Printf("run %s: gearing with %+v", id, set)
	geared, err := gear.GearTeams(inputs, pool, run, alloc, set, func(s string) { log.Printf("run %s: gear: %s", id, s) })
	if err != nil {
		return nil, err
	}
	log.Printf("run %s: geared %d contenders in %s", id, len(geared), time.Since(start).Round(time.Second))

	// 3. Each breakdown: choose, allocate jointly, check, choose again.
	byKey := map[string]int{}
	for i, g := range geared {
		byKey[g.ID] = i
	}
	out := &Result{Teams: res.Teams, Mode: res.Mode, Refined: res.Refined, Artifacts: "mine"}
	for _, b := range []struct {
		name string
		obj  solver.Objective
	}{{"element", solver.Min}, {"element", solver.Sum}, {"any", solver.Min}, {"any", solver.Sum}} {
		bd, err := e.gearBreakdown(b.name, b.obj, kept, geared, byKey, rule, snap.Pins, pool, run, alloc)
		if err != nil {
			return nil, fmt.Errorf("breakdown %s/%v: %w", b.name, b.obj, err)
		}
		out.Breakdowns = append(out.Breakdowns, bd)
	}
	log.Printf("run %s: own artifacts done in %s", id, time.Since(start).Round(time.Second))
	return out, nil
}

// gearBreakdown chooses one breakdown's teams from real-gear numbers and
// gives their members pieces together.
func (e *engine) gearBreakdown(name string, obj solver.Objective, kept []coarse.Result, geared []gear.GearedTeam,
	byKey map[string]int, rule *optimizer.Rule, pins []string, pool []gear.Piece, run gear.Runner, alloc *gear.Allocator) (Breakdown, error) {

	ranking := map[solver.Objective]string{solver.Min: "min", solver.Sum: "sum"}[obj]
	bd := Breakdown{Name: name, Ranking: ranking}
	// dps holds each contender's best-known real-gear DPS in this breakdown:
	// on its own at first, then as checked with the pieces it shares.
	dps := make([]float64, len(geared))
	for i, g := range geared {
		dps[i] = g.DPS
	}
	var prev string
	for round := 1; round <= gearRounds; round++ {
		results := make([]coarse.Result, len(kept))
		for i, r := range kept {
			r.DPS = dps[i]
			results[i] = r
		}
		p, byID := optimizer.Problem(results, optimizer.Alternatives{Rule: rule, Max: 1}) // each team keeps its weapons: the gear was chosen for them
		p.Require = pins
		var sr solver.Result
		var err error
		if name == "element" {
			sr, err = p.ByElementHiGHS(e.highs, optimizer.Elements, obj)
		} else {
			sr, err = p.BestHiGHS(e.highs, anyTeams, obj)
		}
		if errors.Is(err, solver.ErrInfeasible) {
			bd.Error = err.Error()
			return bd, nil
		}
		if err != nil {
			return bd, err
		}
		var picked []*gear.GearedTeam
		var picks []solver.Team
		var keys []string
		for _, t := range sr.Teams {
			if t.ID == "" {
				continue
			}
			k := resultKey(byID[t.ID])
			i, ok := byKey[k]
			if !ok {
				continue
			}
			picked = append(picked, &geared[i])
			picks = append(picks, t)
			keys = append(keys, k)
		}
		sort.Strings(keys)
		sig := strings.Join(keys, ";")
		per, _, checks, err := gear.Joint(picked, pool, run, alloc, ranking, gear.Settings{})
		if err != nil {
			return bd, err
		}
		bd.Teams, bd.Optimal = nil, sr.Optimal
		for ti, t := range picks {
			r := byID[t.ID]
			chk := checks[ti]
			r.DPS, r.DPSSD, r.CharDPS = chk.DPS, chk.DPSSD, chk.CharDPS
			v := teamView(r, t)
			v.Details = e.details(byID[t.ID])
			v.Geared = true
			for mi := range v.Members {
				for _, a := range per[ti] {
					// a.Char is the config's name, which may be short.
					if ch, ok := e.cat.ResolveCharacter(a.Char); ok && ch.Key == v.Members[mi].Key {
						v.Members[mi].Artifacts = pieceViews(a)
					}
				}
			}
			bd.Teams = append(bd.Teams, v)
			dps[byKey[resultKey(byID[t.ID])]] = chk.DPS
		}
		sort.Slice(bd.Teams, func(i, j int) bool { return bd.Teams[i].DPS > bd.Teams[j].DPS })
		if sig == prev {
			break
		}
		prev = sig
	}
	return bd, nil
}

// PieceView is one artifact given to a member, as the results page shows it.
type PieceView struct {
	Index  int      `json:"index"` // position in the run's inventory
	Set    string   `json:"set"`
	Slot   string   `json:"slot"`
	Main   string   `json:"main"`
	Level  int      `json:"level"`
	Rarity int      `json:"rarity"`
	Subs   [][2]any `json:"subs"`
	// Wearer is who has it on now (simulator key), from the GOOD file; empty
	// for nobody.
	Wearer string `json:"wearer,omitempty"`
}

func pieceViews(a gear.Assignment) []PieceView {
	var out []PieceView
	for _, p := range a.Pieces {
		v := PieceView{Index: p.ID, Set: p.Set, Slot: p.Slot, Main: p.Main, Level: p.Level, Rarity: p.Rarity, Wearer: p.Location}
		keys := make([]string, 0, len(p.Stats))
		for k := range p.Stats {
			if k != p.Main {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			v.Subs = append(v.Subs, [2]any{k, p.Stats[k]})
		}
		out = append(out, v)
	}
	return out
}
