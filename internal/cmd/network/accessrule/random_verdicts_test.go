// SPDX-License-Identifier: AGPL-3.0-only

package accessrule

import (
	"fmt"
	"math/rand"
	"testing"
	"testing/synctest"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type step struct {
	at             time.Duration
	status, reason string
	old, edit      bool
}

func history(r *rand.Rand) []step {
	n := r.Intn(7)
	out := make([]step, 0, n)
	at := time.Duration(0)
	for range n {
		at += time.Duration(r.Intn(18))*time.Second + 370*time.Millisecond
		s := step{at: at, status: []string{"False", "False", "False", "Unknown", "True"}[r.Intn(5)], reason: []string{"A", "B"}[r.Intn(2)]}
		switch r.Intn(8) {
		case 0:
			s.old = true
		case 1:
			s.edit = true
		}
		out = append(out, s)
	}
	return out
}

func expect(h []step, settle, timeout time.Duration) (int, time.Duration) {
	reason, since := "", time.Duration(0)
	last := ""
	for i := 0; i <= len(h); i++ {
		next := timeout
		if i < len(h) && h[i].at < timeout {
			next = h[i].at
		}
		if reason != "" && since+settle <= next {
			return ExitNotReady, since + settle
		}
		if next == timeout {
			break
		}
		s := h[i]
		if s.old || s.edit {
			reason, last = "", ""
			continue
		}
		last = s.status
		switch {
		case s.status == "True":
			return ExitOK, s.at
		case s.status != "False":
			reason = ""
		case s.reason != reason:
			reason, since = s.reason, s.at
		}
	}
	if last == "False" {
		return ExitNotReady, timeout
	}
	return ExitTimeout, timeout
}

func TestRandomHistories(t *testing.T) {
	was := settle
	settle = 15 * time.Second
	defer func() { settle = was }()
	codes := map[int]int{}
	for seed := range int64(3000) {
		h := history(rand.New(rand.NewSource(seed)))
		synctest.Test(t, func(t *testing.T) {
			f := world(t)
			start := time.Now()
			f.judge = func(u *unstructured.Unstructured) {
				f.judge = nil
				cur := u.DeepCopy()
				go func() {
					for _, s := range h {
						time.Sleep(time.Until(start.Add(s.at)))
						switch {
						case s.edit:
							cur.SetGeneration(cur.GetGeneration() + 1)
						case s.old:
							setAccepted(cur, s.status, s.reason, "m", cur.GetGeneration()-1)
						default:
							setAccepted(cur, s.status, s.reason, "m", cur.GetGeneration())
						}
						f.store(cur)
						cur = cur.DeepCopy()
					}
				}()
			}
			r := run(f, create...)
			took := time.Since(start)
			code, at := expect(h, settle, defaultWait)
			codes[r.code]++
			if r.code != code || took < at || took > at+500*time.Millisecond {
				t.Errorf("seed %d: exit %d after %s, want %d at %s\n%v\n%v", seed, r.code, took, code, at, fmt.Sprintf("%+v", h), r.e)
			}
			time.Sleep(3 * time.Minute)
		})
		if t.Failed() {
			break
		}
	}
	t.Logf("exits: %v", codes)
}
