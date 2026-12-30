package server

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss/ossfake"
)

const checkpointTestKey = "teams/alpha-team/shared/tasks/t1/meta.json"
const checkpointTestPrefix = "teams/alpha-team/shared/tasks/t1/"

func storeCheckpointArtifact(t *testing.T, store *ossfake.Memory, key, content string) taskArtifact {
	t.Helper()
	data := []byte(content)
	sum := sha256.Sum256(data)
	if err := store.PutObject(t.Context(), key, data); err != nil {
		t.Fatal(err)
	}
	return taskArtifact{Key: key, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))}
}

func cloneArtifacts(artifacts []taskArtifact) []taskArtifact {
	return append([]taskArtifact{}, artifacts...)
}

func TestValidateWorkCheckpointVerifiesOnlyNewArtifacts(t *testing.T) {
	store := ossfake.NewMemory()
	old := &taskCheckpoint{Version: 1}
	for i := range 100 {
		old.Artifacts = append(old.Artifacts, storeCheckpointArtifact(t, store,
			fmt.Sprintf("%scheckpoints/tool-%03d.txt", checkpointTestPrefix, i), fmt.Sprintf("tool output %d", i)))
	}

	store.GetObjectCalls.Store(0)
	next := &taskCheckpoint{Version: 2, Artifacts: cloneArtifacts(old.Artifacts)}
	next.Artifacts = append(next.Artifacts, storeCheckpointArtifact(t, store, checkpointTestPrefix+"checkpoints/tool-100.txt", "new tool output"))
	if err := validateWorkCheckpoint(t.Context(), store, checkpointTestKey, checkpointTestPrefix, old, next); err != nil {
		t.Fatalf("incremental checkpoint rejected: %v", err)
	}
	if got := store.GetObjectCalls.Load(); got != 1 {
		t.Fatalf("validated %d objects for one added artifact, want 1", got)
	}

	begin := &taskCheckpoint{Version: 3, Artifacts: cloneArtifacts(next.Artifacts), Operation: &taskOperation{ID: "tools:100", State: "started"}}
	if err := validateWorkCheckpoint(t.Context(), store, checkpointTestKey, checkpointTestPrefix, next, begin); err != nil {
		t.Fatalf("begin checkpoint rejected: %v", err)
	}
	if got := store.GetObjectCalls.Load(); got != 1 {
		t.Fatalf("begin checkpoint read previously verified artifacts: %d", got)
	}

	reordered := &taskCheckpoint{Version: 3, Artifacts: cloneArtifacts(next.Artifacts)}
	for i, j := 0, len(reordered.Artifacts)-1; i < j; i, j = i+1, j-1 {
		reordered.Artifacts[i], reordered.Artifacts[j] = reordered.Artifacts[j], reordered.Artifacts[i]
	}
	if err := validateWorkCheckpoint(t.Context(), store, checkpointTestKey, checkpointTestPrefix, next, reordered); err != nil {
		t.Fatalf("reordered checkpoint rejected: %v", err)
	}
	if got := store.GetObjectCalls.Load(); got != 1 {
		t.Fatalf("reordered checkpoint re-verified old artifacts: %d", got)
	}

	fresh := &taskCheckpoint{Version: 1, Artifacts: cloneArtifacts(old.Artifacts[:5])}
	store.GetObjectCalls.Store(0)
	if err := validateWorkCheckpoint(t.Context(), store, checkpointTestKey, checkpointTestPrefix, nil, fresh); err != nil {
		t.Fatalf("first checkpoint rejected: %v", err)
	}
	if got := store.GetObjectCalls.Load(); got != 5 {
		t.Fatalf("first checkpoint read %d objects, want 5", got)
	}
}

func TestValidateWorkCheckpointToolLoopIsLinear(t *testing.T) {
	store := ossfake.NewMemory()
	old := &taskCheckpoint{Version: 1}
	store.GetObjectCalls.Store(0)
	for i := range 50 {
		begin := &taskCheckpoint{Version: old.Version + 1, Artifacts: cloneArtifacts(old.Artifacts), Operation: &taskOperation{ID: fmt.Sprintf("tools:%d", i), State: "started"}}
		if err := validateWorkCheckpoint(t.Context(), store, checkpointTestKey, checkpointTestPrefix, old, begin); err != nil {
			t.Fatalf("begin %d rejected: %v", i, err)
		}
		artifact := storeCheckpointArtifact(t, store, fmt.Sprintf("%scheckpoints/tools-%d.txt", checkpointTestPrefix, i), fmt.Sprintf("tool %d output", i))
		finish := &taskCheckpoint{Version: begin.Version + 1, Artifacts: append(cloneArtifacts(begin.Artifacts), artifact), Operation: &taskOperation{ID: fmt.Sprintf("tools:%d", i), State: "verified", Evidence: "persisted tool output"}}
		if err := validateWorkCheckpoint(t.Context(), store, checkpointTestKey, checkpointTestPrefix, begin, finish); err != nil {
			t.Fatalf("finish %d rejected: %v", i, err)
		}
		old = finish
	}
	if got := store.GetObjectCalls.Load(); got != 50 {
		t.Fatalf("50 tool calls read %d objects, want 50", got)
	}
}

func TestValidateWorkCheckpointRejectsInvalidNewArtifacts(t *testing.T) {
	store := ossfake.NewMemory()
	old := &taskCheckpoint{Version: 1}
	for i := range 10 {
		old.Artifacts = append(old.Artifacts, storeCheckpointArtifact(t, store, fmt.Sprintf("%scheckpoints/old-%d.txt", checkpointTestPrefix, i), fmt.Sprintf("old %d", i)))
	}
	valid := storeCheckpointArtifact(t, store, checkpointTestPrefix+"checkpoints/new.txt", "new output")
	missing := taskArtifact{Key: checkpointTestPrefix + "checkpoints/missing.txt", SHA256: valid.SHA256, Size: valid.Size}
	wrongDigest := valid
	wrongDigest.SHA256 = strings.Repeat("0", 64)
	wrongSize := valid
	wrongSize.Size++
	cases := []struct {
		name     string
		artifact taskArtifact
		message  string
		reads    int64
	}{
		{name: "missing", artifact: missing, message: "artifact is not durably readable", reads: 1},
		{name: "digest-mismatch", artifact: wrongDigest, message: "artifact digest mismatch", reads: 1},
		{name: "size-mismatch", artifact: wrongSize, message: "artifact digest mismatch", reads: 1},
		{name: "outside-prefix", artifact: taskArtifact{Key: "teams/other/tasks/t1/checkpoints/new.txt", SHA256: valid.SHA256, Size: valid.Size}, message: "artifact must reference this work's persisted files", reads: 0},
		{name: "unclean-key", artifact: taskArtifact{Key: checkpointTestPrefix + "checkpoints/../new.txt", SHA256: valid.SHA256, Size: valid.Size}, message: "artifact must reference this work's persisted files", reads: 0},
		{name: "checkpoint-key", artifact: taskArtifact{Key: checkpointTestKey, SHA256: valid.SHA256, Size: valid.Size}, message: "artifact must reference this work's persisted files", reads: 0},
		{name: "negative-size", artifact: taskArtifact{Key: valid.Key, SHA256: valid.SHA256, Size: -1}, message: "artifact must reference this work's persisted files", reads: 0},
		{name: "short-digest", artifact: taskArtifact{Key: valid.Key, SHA256: "abc", Size: valid.Size}, message: "artifact must reference this work's persisted files", reads: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store.GetObjectCalls.Store(0)
			next := &taskCheckpoint{Version: 2, Artifacts: append(cloneArtifacts(old.Artifacts), tc.artifact)}
			err := validateWorkCheckpoint(t.Context(), store, checkpointTestKey, checkpointTestPrefix, old, next)
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("got error %v, want %q", err, tc.message)
			}
			if got := store.GetObjectCalls.Load(); got != tc.reads {
				t.Fatalf("read %d objects, want %d", got, tc.reads)
			}
		})
	}
}

func TestValidateWorkCheckpointAlwaysVerifiesResult(t *testing.T) {
	store := ossfake.NewMemory()
	old := &taskCheckpoint{Version: 1}
	for i := range 20 {
		old.Artifacts = append(old.Artifacts, storeCheckpointArtifact(t, store, fmt.Sprintf("%scheckpoints/tool-%d.txt", checkpointTestPrefix, i), fmt.Sprintf("tool %d", i)))
	}
	result := storeCheckpointArtifact(t, store, checkpointTestPrefix+"results/reply.txt", "saved reply")
	old.Result, old.Delivery, old.ReplyTxn = &result, "pending", "stable-reply"

	store.GetObjectCalls.Store(0)
	next := &taskCheckpoint{Version: 2, Artifacts: cloneArtifacts(old.Artifacts), Result: &result, Delivery: "delivered", ReplyTxn: "stable-reply", ReplyEvent: "$event"}
	if err := validateWorkCheckpoint(t.Context(), store, checkpointTestKey, checkpointTestPrefix, old, next); err != nil {
		t.Fatalf("delivery acknowledgement rejected: %v", err)
	}
	if got := store.GetObjectCalls.Load(); got != 1 {
		t.Fatalf("delivery acknowledgement read %d objects, want 1 result", got)
	}

	if err := store.PutObject(t.Context(), result.Key, []byte("tampered reply")); err != nil {
		t.Fatal(err)
	}
	if err := validateWorkCheckpoint(t.Context(), store, checkpointTestKey, checkpointTestPrefix, old, next); err == nil || !strings.Contains(err.Error(), "artifact digest mismatch") {
		t.Fatalf("tampered saved result was not detected: %v", err)
	}
}

func TestValidateWorkCheckpointTrustsPersistedArtifactReferences(t *testing.T) {
	store := ossfake.NewMemory()
	artifact := storeCheckpointArtifact(t, store, checkpointTestPrefix+"checkpoints/old.txt", "original output")
	old := &taskCheckpoint{Version: 1, Artifacts: []taskArtifact{artifact}}
	if err := store.PutObject(t.Context(), artifact.Key, []byte("rewritten after persistence")); err != nil {
		t.Fatal(err)
	}
	store.GetObjectCalls.Store(0)
	added := storeCheckpointArtifact(t, store, checkpointTestPrefix+"checkpoints/new.txt", "new output")
	next := &taskCheckpoint{Version: 2, Artifacts: []taskArtifact{artifact, added}}
	if err := validateWorkCheckpoint(t.Context(), store, checkpointTestKey, checkpointTestPrefix, old, next); err != nil {
		t.Fatalf("persisted artifact reference was re-verified: %v", err)
	}
	if got := store.GetObjectCalls.Load(); got != 1 {
		t.Fatalf("read %d objects, want only the 1 added artifact", got)
	}
}

func TestValidateWorkCheckpointRequiresStorageForRetainedArtifacts(t *testing.T) {
	store := ossfake.NewMemory()
	artifact := storeCheckpointArtifact(t, store, checkpointTestPrefix+"checkpoints/old.txt", "stored output")
	old := &taskCheckpoint{Version: 1, Artifacts: []taskArtifact{artifact}}
	next := &taskCheckpoint{Version: 2, Artifacts: []taskArtifact{artifact}}
	if err := validateWorkCheckpoint(t.Context(), nil, checkpointTestKey, checkpointTestPrefix, old, next); err == nil || !strings.Contains(err.Error(), "artifact storage unavailable") {
		t.Fatalf("missing storage accepted retained artifact: %v", err)
	}
}
