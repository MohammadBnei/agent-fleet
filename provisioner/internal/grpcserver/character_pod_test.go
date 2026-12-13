package grpcserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/MohammadBnei/agent-fleet/provisioner/internal/k8s"
)

// docs/adr/0091 step 6b-1: a role pod with a character gets that character's memory by the stored set and
// Guaranteed resources; no character (or no role) is the pod as before, byte for byte.
func TestCreateWorkerPod_CharacterPod(t *testing.T) {
	s, k8sc, _ := newTestServer(t)
	withRepoVault(t, s)
	ctx := context.Background()
	url := repoRequest(t, "x").RepoUrl // one origin for every pod, so the Jobs compare
	job := func(id, role, character, set string) *corev1.PodSpec {
		req := repoRequest(t, id)
		req.RepoUrl = url
		req.Role, req.Character, req.TrustSet = role, character, set
		if _, err := s.CreateWorkerPod(ctx, req); err != nil {
			t.Fatal(err)
		}
		j, err := k8sc.Core.BatchV1().Jobs("agent-fleet").Get(ctx, k8s.WorkerResourceName(id), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return &j.Spec.Template.Spec
	}
	sidecar := func(ps *corev1.PodSpec) (env, rw []string) {
		for _, c := range ps.InitContainers {
			if c.Name != "sidecar" {
				continue
			}
			for _, e := range c.Env {
				env = append(env, e.Name+"="+e.Value)
			}
			for _, m := range c.VolumeMounts {
				if strings.HasPrefix(m.MountPath, "/memory/") && !m.ReadOnly {
					rw = append(rw, m.MountPath)
				}
			}
		}
		return
	}
	// C without A: memory read-write in the sidecar, Guaranteed worker.
	ps := job("ch-bc", "ops", "kai", "BC")
	env, rw := sidecar(ps)
	if !strings.Contains(strings.Join(env, " "), "FLEET_AGENT_NAME=kai") || len(rw) != 1 || rw[0] != "/memory/agent-kai-memory" {
		t.Errorf("BC: env %v rw %v, want kai memory rw", env, rw)
	}
	if r := ps.Containers[0].Resources; r.Requests.Cpu().Cmp(*r.Limits.Cpu()) != 0 || r.Requests.Memory().Cmp(*r.Limits.Memory()) != 0 {
		t.Errorf("worker not Guaranteed: %v", r)
	}
	// A in the set: quarantine only, never memory.
	if _, rw := sidecar(job("ch-ab", "ops", "kai", "AB")); len(rw) != 1 || rw[0] != "/memory/agent-kai-quarantine" {
		t.Errorf("AB: rw %v, want quarantine only", rw)
	}
	// No character, or no role: identical to a pod that never heard of characters.
	norm := func(ps *corev1.PodSpec, id string) string {
		b, _ := json.Marshal(ps)
		return strings.NewReplacer(id, "ID", strings.ReplaceAll(id, "-", ""), "ID").Replace(string(b))
	}
	for _, tc := range []struct{ id, role, character string }{{"qx-a", "", ""}, {"qx-b", "ops", ""}, {"qx-c", "", "kai"}} {
		base := job(tc.id+"-base", tc.role, "", "BC")
		got := job(tc.id, tc.role, tc.character, "BC")
		if norm(base, tc.id+"-base") != norm(got, tc.id) {
			a, b := norm(base, tc.id+"-base"), norm(got, tc.id)
			i := 0
			for i < len(a) && i < len(b) && a[i] == b[i] {
				i++
			}
			t.Errorf("%+v: pod differs from the no-character pod at %d: %q vs %q", tc, i, a[max(0, i-60):min(len(a), i+60)], b[max(0, i-60):min(len(b), i+60)])
		}
	}
	// A character pod never gets tool keys; and it answers character_applied.
	{
		req := repoRequest(t, "ch-keys")
		req.RepoUrl, req.Role, req.Character, req.TrustSet, req.ToolKeys = url, "ops", "kai", "BC", []string{"cluster-access"}
		if _, err := s.CreateWorkerPod(ctx, req); err == nil {
			t.Error("a character pod with tool keys was accepted")
		}
		req = repoRequest(t, "ch-ok")
		req.RepoUrl, req.Role, req.Character, req.TrustSet = url, "ops", "kai", "BC"
		if resp, err := s.CreateWorkerPod(ctx, req); err != nil || !resp.GetCharacterApplied() {
			t.Errorf("character_applied = %v (%v), want true", resp.GetCharacterApplied(), err)
		}
		req = repoRequest(t, "ch-none")
		req.RepoUrl = url
		if resp, err := s.CreateWorkerPod(ctx, req); err != nil || resp.GetCharacterApplied() {
			t.Errorf("plain pod: character_applied = %v (%v), want false", resp.GetCharacterApplied(), err)
		}
	}
	// A bad name or set is refused before anything is minted.
	for _, c := range [][2]string{{"Bad_Name", "BC"}, {"kai", ""}, {"kai", "XYZ"}} {
		req := repoRequest(t, "ch-bad")
		req.Role, req.Character, req.TrustSet = "ops", c[0], c[1]
		if _, err := s.CreateWorkerPod(ctx, req); err == nil {
			t.Errorf("character %q set %q was accepted", c[0], c[1])
		}
	}
}
