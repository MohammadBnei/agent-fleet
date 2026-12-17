package grpcserver

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentfleetv1 "github.com/MohammadBnei/agent-fleet/proto/gen/go/agentfleet/v1"

	"github.com/MohammadBnei/agent-fleet/provisioner/internal/k8s"
)

// A create refused for a live Job reports no pod event: PROVISIONING/CREATED over the row of a session whose pod
// is the old one (or being deleted) left it live with no pod.
func TestCreateWorkerPod_RefusalForALiveJobReportsNothing(t *testing.T) {
	now := metav1.Now()
	for name, job := range map[string]*batchv1.Job{
		"running":  {},
		"deleting": {ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now, Finalizers: []string{"foregroundDeletion"}}},
	} {
		t.Run(name, func(t *testing.T) {
			s, k8sc, reporter := newTestServer(t)
			ctx := context.Background()
			job.Name, job.Namespace = k8s.WorkerResourceName("task-1"), k8sc.Namespace
			if _, err := k8sc.Core.BatchV1().Jobs(k8sc.Namespace).Create(ctx, job, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			_, err := s.CreateWorkerPod(ctx, &agentfleetv1.CreateWorkerPodRequest{
				SessionId: "task-1", Repo: "dream-analyst", RepoUrl: newTestOriginRepo(t), BaseBranch: "main",
			})
			if status.Code(err) != codes.FailedPrecondition {
				t.Fatalf("err = %v, want FailedPrecondition", err)
			}
			if len(reporter.events) != 0 {
				t.Fatalf("a refused create reported %+v", reporter.events)
			}
		})
	}
}

// Definition sessions are retired (docs/adr/0091 step 12): a request carrying a definition profile is refused before
// anything is reported, minted or created.
func TestCreateWorkerPod_DefinitionRequestRefused(t *testing.T) {
	s, k8sc, reporter := newTestServer(t)
	_, err := s.CreateWorkerPod(context.Background(), &agentfleetv1.CreateWorkerPodRequest{
		SessionId: "task-1", Repo: "r", RepoUrl: newTestOriginRepo(t), BaseBranch: "main",
		Definition: &agentfleetv1.DefinitionPodProfile{Name: "dev-x", GitAuthorName: "a", GitAuthorEmail: "a@bnei.dev"},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("err = %v, want InvalidArgument", err)
	}
	if len(reporter.events) != 0 || jobCount(t, k8sc) != 0 {
		t.Fatalf("a refused definition request reported %+v / created %d jobs", reporter.events, jobCount(t, k8sc))
	}
}
