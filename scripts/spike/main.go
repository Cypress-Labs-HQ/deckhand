// Throwaway protocol probe for the job-queue design spike. NOT part of the
// product. It opens a message session on its own scale set and logs every
// message verbatim while (by default) acquiring nothing, to answer:
//
//  1. does GitHub re-offer a JobAvailable that was not acquired (per poll,
//     and on a fresh session)?
//  2. does maxCapacity bound offers or assignments?
//  3. how long until an acquired-but-never-started job is re-queued?
//
// Usage: go run ./scripts/spike -config ~/.deckhand/instances/X/config.yaml \
//	[-name deckhand-spike] [-cap 4] [-acquire none|first] [-delete]
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/actions/scaleset"

	"github.com/roark-dev/deckhand/internal/config"
)

type seen struct {
	first, last time.Time
	count       int
	runID       int64
	name        string
	queued      time.Time
}

func main() {
	cfgPath := flag.String("config", "", "deckhand config file (for github url + auth)")
	name := flag.String("name", "deckhand-spike", "scale set name (created if missing)")
	maxCap := flag.Int("cap", 4, "maxCapacity to advertise on GetMessage")
	acquire := flag.String("acquire", "none", "none | first (acquire the first offered job once, never run it)")
	del := flag.Bool("delete", false, "delete the scale set and exit")
	flag.Parse()
	log.SetFlags(log.Ltime | log.Lmicroseconds)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}
	client, err := cfg.ScalesetClient()
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	const groupID = 1 // repo-level default runner group
	ss, err := client.GetRunnerScaleSet(ctx, groupID, *name)
	if err != nil {
		log.Fatal(err)
	}
	if *del {
		if ss == nil {
			log.Printf("scale set %q not found; nothing to delete", *name)
			return
		}
		if err := client.DeleteRunnerScaleSet(ctx, ss.ID); err != nil {
			log.Fatal(err)
		}
		log.Printf("deleted scale set %q id=%d", ss.Name, ss.ID)
		return
	}
	if ss == nil {
		ss, err = client.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{
			Name:          *name,
			RunnerGroupID: groupID,
			Labels:        []scaleset.Label{{Name: *name, Type: "System"}},
			RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
		})
		if err != nil {
			log.Fatal(err)
		}
		log.Printf("created scale set %q id=%d", ss.Name, ss.ID)
	} else {
		log.Printf("using scale set %q id=%d", ss.Name, ss.ID)
	}

	host, _ := os.Hostname()
	session, err := client.MessageSessionClient(ctx, ss.ID, host+"-spike")
	if err != nil {
		log.Fatal(err)
	}
	defer session.Close(context.WithoutCancel(ctx))
	init := session.Session()
	log.Printf("SESSION %s initial stats: %s", init.SessionID, stats(init.Statistics))

	offers := map[int64]*seen{}
	acquired := false
	var lastID int
	for ctx.Err() == nil {
		t0 := time.Now()
		msg, err := session.GetMessage(ctx, lastID, *maxCap)
		el := time.Since(t0).Round(100 * time.Millisecond)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			log.Printf("GetMessage error after %s: %v", el, err)
			time.Sleep(2 * time.Second)
			continue
		}
		if msg == nil {
			log.Printf("poll: 202 no message after %s (cap=%d)", el, *maxCap)
			continue
		}
		lastID = msg.MessageID
		log.Printf("MSG id=%d after %s stats: %s", msg.MessageID, el, stats(msg.Statistics))
		if raw, err := json.Marshal(msg); err == nil {
			log.Printf("  RAW %s", raw)
		}
		var ids []int64
		for _, j := range msg.JobAvailableMessages {
			s := offers[j.RunnerRequestID]
			if s == nil {
				s = &seen{first: time.Now(), runID: j.WorkflowRunID, name: j.JobDisplayName, queued: j.QueueTime}
				offers[j.RunnerRequestID] = s
			}
			s.count++
			s.last = time.Now()
			log.Printf("  JobAvailable req=%d run=%d job=%q event=%s ref=%s labels=%v queued=%s ssAssign=%s (seen %dx, first %s ago)",
				j.RunnerRequestID, j.WorkflowRunID, j.JobDisplayName, j.EventName, j.JobWorkflowRef, j.RequestLabels,
				j.QueueTime.Format(time.TimeOnly), j.ScaleSetAssignTime.Format(time.TimeOnly), s.count, time.Since(s.first).Round(time.Second))
			ids = append(ids, j.RunnerRequestID)
		}
		for _, j := range msg.JobAssignedMessages {
			log.Printf("  JobAssigned req=%d run=%d job=%q queued=%s ssAssign=%s", j.RunnerRequestID, j.WorkflowRunID, j.JobDisplayName,
				j.QueueTime.Format(time.TimeOnly), j.ScaleSetAssignTime.Format(time.TimeOnly))
		}
		for _, j := range msg.JobStartedMessages {
			log.Printf("  JobStarted req=%d run=%d job=%q runner=%s", j.RunnerRequestID, j.WorkflowRunID, j.JobDisplayName, j.RunnerName)
		}
		for _, j := range msg.JobCompletedMessages {
			log.Printf("  JobCompleted req=%d run=%d job=%q result=%s runner=%s ssAssign=%s finish=%s", j.RunnerRequestID, j.WorkflowRunID,
				j.JobDisplayName, j.Result, j.RunnerName, j.ScaleSetAssignTime.Format(time.TimeOnly), j.FinishTime.Format(time.TimeOnly))
		}
		if *acquire == "first" && !acquired && len(ids) > 0 {
			got, err := session.AcquireJobs(ctx, ids[:1])
			log.Printf("  ACQUIRE %v -> got %v err=%v (never spawning a runner)", ids[:1], got, err)
			acquired = true
		}
		if err := session.DeleteMessage(ctx, msg.MessageID); err != nil {
			log.Printf("  DeleteMessage error: %v", err)
		}
	}

	// Summary of every distinct offer and how often it was re-delivered.
	keys := make([]int64, 0, len(offers))
	for k := range offers {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	var b strings.Builder
	fmt.Fprintf(&b, "\nSUMMARY: %d distinct JobAvailable offers\n", len(keys))
	for _, k := range keys {
		s := offers[k]
		fmt.Fprintf(&b, "  req=%d run=%d %q offered %dx over %s (queued %s)\n", k, s.runID, s.name, s.count, s.last.Sub(s.first).Round(time.Second), s.queued.Format(time.TimeOnly))
	}
	log.Print(b.String())
}

func stats(s *scaleset.RunnerScaleSetStatistic) string {
	if s == nil {
		return "<nil>"
	}
	return fmt.Sprintf("available=%d acquired=%d assigned=%d running=%d registered=%d busy=%d idle=%d",
		s.TotalAvailableJobs, s.TotalAcquiredJobs, s.TotalAssignedJobs, s.TotalRunningJobs,
		s.TotalRegisteredRunners, s.TotalBusyRunners, s.TotalIdleRunners)
}
