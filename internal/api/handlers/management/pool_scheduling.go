package management

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"gopkg.in/yaml.v3"
)

type poolSchedulingWrite struct {
	Policy     *config.PoolPolicy     `yaml:"policy" json:"policy"`
	Experiment *config.PoolExperiment `yaml:"experiment" json:"experiment"`
	Revision   uint64                 `yaml:"revision" json:"revision"`
}

func (h *Handler) PoolSchedulingWorkspace(c *gin.Context) {
	h.poolMutationMu.Lock()
	defer h.poolMutationMu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	diskCfg, p, _, err := h.readPoolConfig(c.Param("id"))
	if err != nil {
		poolSchedulingReadError(c, err)
		return
	}
	if h.authManager == nil {
		c.JSON(503, gin.H{"error": "pool_state_unavailable"})
		return
	}
	view, _ := h.authManager.PoolSchedulingView(p.ID)
	view.ID, view.Name, view.Enabled, view.Legacy = p.ID, p.Name, p.IsEnabled(), p.Scheduling == nil
	if diskCfg != nil && !diskCfg.AccountPools.Enabled {
		view.IsolationEnabled = false
	}
	view.Scheduling = p.Scheduling
	view.StorageWritable = true
	if _, remote := h.tokenStore.(interface{ PersistConfig(context.Context) error }); remote {
		view.StorageWritable = false
	}
	operations, errOps := h.poolOperations(p.ID)
	if errOps != nil {
		c.JSON(503, gin.H{"error": "pool_audit_unavailable"})
		return
	}
	pending := []gin.H{}
	for _, op := range operations {
		if op.State == "prepared" {
			pending = append(pending, gin.H{"operation_id": op.ID, "revision": op.After.Revision})
		}
	}
	c.Header("ETag", h.schedulingETag(p))
	c.Header("Cache-Control", "no-store")
	c.JSON(200, gin.H{"workspace": view, "pending_operations": pending})
}

func poolSchedulingReadError(c *gin.Context, err error) {
	if os.IsNotExist(err) {
		c.JSON(404, gin.H{"error": "pool_not_found"})
	} else {
		c.JSON(503, gin.H{"error": "pool_state_unavailable"})
	}
}

func safePoolPersistMessage(err error) string {
	switch {
	case errors.Is(err, syscall.EXDEV), errors.Is(err, syscall.EBUSY):
		return "atomic config replacement failed; mount the config directory instead of a single config.yaml file"
	case errors.Is(err, os.ErrPermission), errors.Is(err, syscall.EROFS):
		return "config directory is not writable by the CPA process"
	case errors.Is(err, syscall.ENOSPC):
		return "no space left on the config filesystem"
	default:
		return "failed to atomically replace config file"
	}
}

func readPoolWrite(c *gin.Context, target any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1024*1024)
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(400, gin.H{"error": "invalid_policy", "message": "failed to read request body"})
		return false
	}
	decoder := yaml.NewDecoder(bytes.NewReader(body))
	decoder.KnownFields(true)
	if err = decoder.Decode(target); err != nil {
		c.JSON(422, gin.H{"error": "invalid_policy", "message": "invalid field type or unknown field in policy payload"})
		return false
	}
	var trailing any
	if err = decoder.Decode(&trailing); err != io.EOF {
		c.JSON(422, gin.H{"error": "invalid_policy", "message": "unexpected trailing data in request payload"})
		return false
	}
	return true
}

func (h *Handler) ValidatePoolScheduling(c *gin.Context) {
	var req poolSchedulingWrite
	if !readPoolWrite(c, &req) {
		return
	}
	if h.authManager == nil || req.Policy == nil {
		c.JSON(422, gin.H{"error": "invalid_policy", "message": "policy payload is required"})
		return
	}
	if err := h.authManager.ValidatePoolPolicy(c.Param("id"), *req.Policy); err != nil {
		c.JSON(422, gin.H{"error": "invalid_policy", "message": err.Error()})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(200, gin.H{"valid": true, "policy": req.Policy})
}

func (h *Handler) ExplainPoolScheduling(c *gin.Context) {
	var req struct {
		Model    string             `yaml:"model"`
		Protocol string             `yaml:"protocol"`
		Policy   *config.PoolPolicy `yaml:"policy,omitempty"`
	}
	if !readPoolWrite(c, &req) {
		return
	}
	if h.authManager == nil {
		c.JSON(503, gin.H{"error": "pool_state_unavailable"})
		return
	}
	if req.Model == "" || len(req.Model) > 256 {
		c.JSON(422, gin.H{"error": "invalid_model", "message": "model name is required"})
		return
	}
	switch req.Protocol {
	case "", "openai", "responses", "anthropic", "gemini":
	default:
		c.JSON(501, gin.H{"error": "pool_protocol_unsupported"})
		return
	}
	result, err := h.authManager.ExplainPool(c.Param("id"), req.Model, req.Policy)
	if err != nil {
		c.JSON(422, gin.H{"error": "invalid_policy", "message": err.Error()})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(200, result)
}

func (h *Handler) PutPoolSchedulingPolicy(c *gin.Context) { h.mutatePoolScheduling(c, "policy") }
func (h *Handler) PutPoolSchedulingExperiment(c *gin.Context) {
	h.mutatePoolScheduling(c, "experiment")
}
func (h *Handler) PromotePoolScheduling(c *gin.Context)  { h.mutatePoolScheduling(c, "promotion") }
func (h *Handler) RollbackPoolScheduling(c *gin.Context) { h.mutatePoolScheduling(c, "rollback") }

func (h *Handler) mutatePoolScheduling(c *gin.Context, kind string) {
	var req poolSchedulingWrite
	if !readPoolWrite(c, &req) {
		return
	}
	operationID := c.GetHeader("Idempotency-Key")
	parsed, errID := uuid.Parse(operationID)
	if errID != nil || parsed.String() != operationID {
		c.JSON(400, gin.H{"error": "idempotency_key_required"})
		return
	}
	if c.GetHeader("If-Match") == "" {
		c.JSON(428, gin.H{"error": "precondition_required"})
		return
	}
	h.poolMutationMu.Lock()
	defer h.poolMutationMu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.authManager == nil {
		c.JSON(503, gin.H{"error": "pool_state_unavailable"})
		return
	}
	// Remote mirrors do not offer this local commit's required atomic/CAS contract.
	if _, remote := h.tokenStore.(interface{ PersistConfig(context.Context) error }); remote {
		c.JSON(501, gin.H{"error": "storage_capability_unsupported"})
		return
	}
	_, p, raw, err := h.readPoolConfig(c.Param("id"))
	if err != nil {
		poolSchedulingReadError(c, err)
		return
	}
	digest := poolContentDigest(struct {
		Kind    string
		Request poolSchedulingWrite
	}{kind, req})
	if previous, errRead := h.readPoolOperation(p.ID, operationID); errRead == nil {
		if previous.Digest != digest || previous.PoolID != p.ID {
			c.JSON(409, gin.H{"error": "idempotency_conflict"})
			return
		}
		if errRecover := h.recoverPoolOperationLocked(c, previous, p); errRecover != nil {
			c.JSON(503, gin.H{"error": "pool_audit_unavailable"})
			return
		}
		h.respondPoolOperation(c, previous, p)
		return
	} else if !os.IsNotExist(errRead) {
		c.JSON(503, gin.H{"error": "pool_audit_unavailable"})
		return
	}
	if c.GetHeader("If-Match") != h.schedulingETag(p) {
		c.JSON(412, gin.H{"error": "policy_conflict"})
		return
	}
	if view, ok := h.authManager.PoolSchedulingView(p.ID); !ok || view.Drift {
		c.JSON(409, gin.H{"error": "pool_state_unavailable"})
		return
	}
	if h.authManager.HomeEnabled() {
		c.JSON(501, gin.H{"error": "pool_protocol_unsupported"})
		return
	}
	next := config.PoolScheduling{SchemaVersion: 1, InstanceID: "pool-" + uuid.NewString(), Revision: 1, PolicyRevision: 1, ActivePolicy: h.authManager.LegacyPoolPolicy(p.ID), Experiment: config.PoolExperiment{Mode: "off"}}
	if p.Scheduling != nil {
		next = *p.Scheduling
		next.Revision++
	}
	ops, errOps := h.poolOperations(p.ID)
	if errOps != nil {
		c.JSON(503, gin.H{"error": "pool_audit_unavailable"})
		return
	}
	if len(ops) >= poolAuditMaxRecords {
		c.JSON(503, gin.H{"error": "pool_audit_capacity_exhausted"})
		return
	}
	for _, op := range ops {
		if op.State == "prepared" {
			c.JSON(409, gin.H{"error": "policy_activation_pending", "operation_id": op.ID})
			return
		}
	}
	switch kind {
	case "policy":
		if req.Policy == nil {
			c.JSON(422, gin.H{"error": "invalid_policy", "message": "policy payload is required"})
			return
		}
		if req.Policy.Selection.Algorithm == "quota-aware" {
			alreadyQuota := p.Scheduling != nil && p.Scheduling.ActivePolicy.Selection.Algorithm == "quota-aware"
			if !alreadyQuota {
				c.JSON(409, gin.H{
					"error":   "quota_requires_experiment",
					"message": "quota-aware scheduling must first be evaluated in Policy Experiments (shadow and canary) before promotion",
				})
				return
			}
			if !h.authManager.PoolQuotaPolicyReady(p.ID, *req.Policy) {
				c.JSON(409, gin.H{"error": "quota_evidence_insufficient"})
				return
			}
		}
		next.ActivePolicy = *req.Policy
		next.PolicyRevision = next.Revision
		next.Experiment = config.PoolExperiment{Mode: "off"}
	case "experiment":
		if p.Scheduling == nil || req.Experiment == nil {
			c.JSON(422, gin.H{"error": "invalid_experiment", "message": "enable independent scheduling before running experiments"})
			return
		}
		next.Experiment = *req.Experiment
		if next.Experiment.Mode == "off" {
			next.Experiment = config.PoolExperiment{Mode: "off"}
		}
		if next.Experiment.Mode == "canary" {
			previous := p.Scheduling.Experiment
			if previous.ID != next.Experiment.ID || previous.Mode == "off" || previous.BaselineRevision != next.PolicyRevision || !reflect.DeepEqual(previous.CandidatePolicy, next.Experiment.CandidatePolicy) || previous.MinSamples != next.Experiment.MinSamples || previous.MinObservation != next.Experiment.MinObservation {
				c.JSON(409, gin.H{"error": "experiment_baseline_changed"})
				return
			}
			view, _ := h.authManager.PoolSchedulingView(p.ID)
			if view.EffectiveRevision != p.Scheduling.Revision || !poolCanaryEvidenceReady(previous, next.Experiment, view) {
				reqSamples, reqWindow := previous.EvidenceRequirements()
				metrics := view.ExperimentMetrics[0]
				got := metrics.Comparable
				if previous.Mode == "canary" {
					metrics = view.ExperimentMetrics[2]
					got = metrics.Attempts
				}
				elapsed := metrics.WindowEnd.Sub(metrics.WindowStart).Truncate(time.Second)
				c.JSON(409, gin.H{
					"error":   "experiment_evidence_insufficient",
					"message": fmt.Sprintf("collected %d/%d samples over %s/%s", got, reqSamples, elapsed, reqWindow),
				})
				return
			}
		}
		if next.Experiment.Mode != "off" {
			next.Experiment.BaselineRevision = next.PolicyRevision
			if next.Experiment.ID == "" {
				next.Experiment.ID = "trial-" + uuid.NewString()
			}
		}
	case "promotion":
		if next.Experiment.Mode != "canary" || next.Experiment.CandidatePolicy == nil {
			c.JSON(409, gin.H{"error": "experiment_not_ready"})
			return
		}
		view, _ := h.authManager.PoolSchedulingView(p.ID)
		samples, window := next.Experiment.EvidenceRequirements()
		evidence := view.ExperimentMetrics[2]
		if view.EffectiveRevision != p.Scheduling.Revision || evidence.Attempts < samples || evidence.WindowEnd.Sub(evidence.WindowStart) < window {
			elapsed := evidence.WindowEnd.Sub(evidence.WindowStart).Truncate(time.Second)
			c.JSON(409, gin.H{
				"error":   "experiment_evidence_insufficient",
				"message": fmt.Sprintf("collected %d/%d candidate attempts over %s/%s", evidence.Attempts, samples, elapsed, window),
			})
			return
		}
		next.ActivePolicy = *next.Experiment.CandidatePolicy
		next.PolicyRevision = next.Revision
		next.Experiment = config.PoolExperiment{Mode: "off"}
	case "rollback":
		found := false
		for _, op := range ops {
			if op.InstanceID == next.InstanceID && op.State == "committed" && op.After.PolicyRevision == req.Revision {
				next.ActivePolicy = op.After.ActivePolicy
				found = true
				break
			}
		}
		if !found {
			c.JSON(404, gin.H{"error": "revision_not_found"})
			return
		}
		next.PolicyRevision = next.Revision
		next.Experiment = config.PoolExperiment{Mode: "off"}
	}
	if errVal := next.Validate(); errVal != nil {
		c.JSON(422, gin.H{"error": "invalid_policy", "message": errVal.Error()})
		return
	}
	if errVal := h.authManager.ValidatePoolPolicy(p.ID, next.ActivePolicy); errVal != nil {
		c.JSON(422, gin.H{"error": "invalid_policy", "message": errVal.Error()})
		return
	}
	if next.Experiment.CandidatePolicy != nil {
		if errVal := h.authManager.ValidatePoolPolicy(p.ID, *next.Experiment.CandidatePolicy); errVal != nil {
			c.JSON(422, gin.H{"error": "invalid_candidate_policy", "message": errVal.Error()})
			return
		}
	}
	if next.Experiment.Mode != "off" && (next.Experiment.CandidatePolicy.Admission != next.ActivePolicy.Admission || next.Experiment.CandidatePolicy.RateLimit != next.ActivePolicy.RateLimit) {
		c.JSON(422, gin.H{"error": "experiment_admission_mismatch", "message": "candidate admission and RPM rate-limit settings must match the active policy during an experiment"})
		return
	}
	if next.Experiment.Mode == "canary" && !h.authManager.PoolQuotaPolicyReady(p.ID, *next.Experiment.CandidatePolicy) {
		c.JSON(409, gin.H{"error": "quota_evidence_insufficient"})
		return
	}
	raw, err = h.pinPoolSchedulingIdentities(raw, p.ID)
	if err != nil {
		c.JSON(503, gin.H{"error": "pool_state_unavailable"})
		return
	}
	data, updated, errBuild := poolConfigBytes(raw, p.ID, next)
	if errBuild != nil {
		c.JSON(422, gin.H{"error": "invalid_policy", "message": "failed to build updated pool configuration"})
		return
	}
	op := poolSchedulingOperation{ID: operationID, PoolID: p.ID, InstanceID: next.InstanceID, Kind: kind, Digest: digest, State: "prepared", CreatedAt: time.Now().UTC(), Before: p.Scheduling, After: next}
	if err = h.writePoolOperation(op); err != nil {
		c.JSON(503, gin.H{"error": "pool_audit_unavailable", "message": safePoolPersistMessage(err)})
		return
	}
	path, errPath := filepath.EvalSymlinks(h.configFilePath)
	if errPath == nil {
		info, errStat := os.Stat(path)
		if errStat != nil {
			errPath = errStat
		} else {
			writer := h.poolConfigWriter
			if writer == nil {
				writer = writePoolAtomic
			}
			errPath = writer(path, data, info.Mode().Perm())
		}
	}
	if errPath != nil {
		if saved, errRead := os.ReadFile(h.configFilePath); errRead == nil && bytes.Equal(saved, data) {
			c.JSON(202, gin.H{"error": "policy_activation_pending", "operation_id": operationID, "persisted_revision": next.Revision})
			return
		}
		op.State = "failed"
		_ = h.writePoolOperation(op)
		c.JSON(503, gin.H{"error": "policy_persist_failed", "operation_id": operationID, "message": safePoolPersistMessage(errPath)})
		return
	}
	op.State = "committed"
	if err = h.writePoolOperation(op); err != nil {
		c.JSON(202, gin.H{"error": "policy_activation_pending", "operation_id": operationID, "persisted_revision": next.Revision})
		return
	}
	if h.cfg != nil {
		updated.Home = h.cfg.Home
	}
	updated.SourceHash = config.ComputeSourceHash(data)
	h.cfg = updated
	h.authManager.SetConfigSnapshot(updated)
	h.reloadConfigAfterManagementSaveAsync(c.Request.Context(), h.reloadSnapshotConfigLocked())
	p.Scheduling = &next
	p.Strategy = ""
	h.respondPoolOperation(c, &op, p)
}

func (h *Handler) respondPoolOperation(c *gin.Context, op *poolSchedulingOperation, p config.AccountPool) {
	view, _ := h.authManager.PoolSchedulingView(p.ID)
	globalEnabled := view.IsolationEnabled && (h.cfg == nil || h.cfg.AccountPools.Enabled)
	state := op.State
	status := 200
	errCode := ""
	if state == "prepared" {
		state = "pending"
		status = 202
	} else if state == "failed" {
		status = 409
		errCode = "policy_persist_failed"
	} else if p.Scheduling == nil || p.Scheduling.InstanceID != op.InstanceID || p.Scheduling.Revision < op.After.Revision {
		state = "not_committed"
		status = 409
		errCode = "policy_conflict"
	} else if p.Scheduling.Revision > op.After.Revision {
		state = "superseded"
	} else if !reflect.DeepEqual(*p.Scheduling, op.After) || view.Drift {
		state = "not_committed"
		status = 409
		errCode = "policy_conflict"
	} else if !p.IsEnabled() || !globalEnabled {
		state = "saved_disabled"
	} else if view.EffectiveRevision != op.After.Revision {
		state = "pending"
		status = 202
	} else {
		state = "effective"
	}
	c.Header("Cache-Control", "no-store")
	c.Header("ETag", h.schedulingETag(p))
	persisted := uint64(0)
	if p.Scheduling != nil {
		persisted = p.Scheduling.Revision
	}
	body := gin.H{
		"operation_id":       op.ID,
		"state":              state,
		"target_revision":    op.After.Revision,
		"persisted_revision": persisted,
		"effective_revision": view.EffectiveRevision,
	}
	if errCode != "" {
		body["error"] = errCode
	}
	c.JSON(status, body)
}

func (h *Handler) GetPoolSchedulingOperation(c *gin.Context) {
	h.poolMutationMu.Lock()
	defer h.poolMutationMu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	_, p, _, err := h.readPoolConfig(c.Param("id"))
	if err != nil {
		poolSchedulingReadError(c, err)
		return
	}
	op, err := h.readPoolOperation(p.ID, c.Param("operation_id"))
	if err != nil {
		if os.IsNotExist(err) {
			c.JSON(404, gin.H{"error": "operation_not_found"})
		} else {
			c.JSON(503, gin.H{"error": "pool_audit_unavailable"})
		}
		return
	}
	if h.authManager == nil {
		c.JSON(503, gin.H{"error": "pool_state_unavailable"})
		return
	}
	if err = h.recoverPoolOperationLocked(c, op, p); err != nil {
		c.JSON(503, gin.H{"error": "pool_audit_unavailable"})
		return
	}
	h.respondPoolOperation(c, op, p)
}

func poolCanaryEvidenceReady(previous, next config.PoolExperiment, view cliproxyauth.PoolSchedulingView) bool {
	samples, window := previous.EvidenceRequirements()
	metrics := view.ExperimentMetrics[0]
	count := metrics.Comparable
	if previous.Mode == "canary" {
		// Reducing exposure must remain possible even after the shadow window expires.
		if next.Percentage <= previous.Percentage {
			return true
		}
		metrics = view.ExperimentMetrics[2]
		count = metrics.Attempts
	}
	return count >= samples && metrics.WindowEnd.Sub(metrics.WindowStart) >= window
}

func (h *Handler) recoverPoolOperationLocked(c *gin.Context, op *poolSchedulingOperation, p config.AccountPool) error {
	if op.State == "prepared" {
		if p.Scheduling != nil && reflect.DeepEqual(op.After, *p.Scheduling) {
			op.State = "committed"
		} else if p.Scheduling != nil && p.Scheduling.InstanceID == op.InstanceID && p.Scheduling.Revision > op.After.Revision {
			op.State = "superseded"
		} else {
			op.State = "failed"
		}
		if err := h.writePoolOperation(*op); err != nil {
			return err
		}
	}
	if op.State == "committed" && p.Scheduling != nil && reflect.DeepEqual(op.After, *p.Scheduling) {
		view, _ := h.authManager.PoolSchedulingView(p.ID)
		if view.EffectiveRevision != op.After.Revision {
			cfg, _, data, err := h.readPoolConfig(p.ID)
			if err != nil {
				return err
			}
			if h.cfg != nil {
				cfg.Home = h.cfg.Home
			}
			cfg.SourceHash = config.ComputeSourceHash(data)
			h.cfg = cfg
			h.authManager.SetConfigSnapshot(cfg)
			h.reloadConfigAfterManagementSaveAsync(c.Request.Context(), h.reloadSnapshotConfigLocked())
		}
	}
	return nil
}

func (h *Handler) GetPoolSchedulingRevisions(c *gin.Context) {
	h.poolMutationMu.Lock()
	defer h.poolMutationMu.Unlock()
	ops, err := h.poolOperations(c.Param("id"))
	if err != nil {
		c.JSON(503, gin.H{"error": "pool_audit_unavailable"})
		return
	}
	if len(ops) > 100 {
		ops = ops[:100]
	}
	c.Header("Cache-Control", "no-store")
	items := make([]gin.H, 0, len(ops))
	for _, op := range ops {
		items = append(items, gin.H{"operation_id": op.ID, "instance_id": op.InstanceID, "kind": op.Kind, "state": op.State, "created_at": op.CreatedAt, "revision": op.After.Revision, "policy_revision": op.After.PolicyRevision, "algorithm": op.After.ActivePolicy.Selection.Algorithm})
	}
	c.JSON(200, gin.H{"items": items})
}

func (h *Handler) GetPoolSchedulingRevision(c *gin.Context) {
	revision, err := strconv.ParseUint(c.Param("revision"), 10, 64)
	if err != nil || revision == 0 {
		c.JSON(400, gin.H{"error": "invalid_revision"})
		return
	}
	h.poolMutationMu.Lock()
	defer h.poolMutationMu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	_, p, _, err := h.readPoolConfig(c.Param("id"))
	if err != nil {
		poolSchedulingReadError(c, err)
		return
	}
	ops, err := h.poolOperations(p.ID)
	if err != nil {
		c.JSON(503, gin.H{"error": "pool_audit_unavailable"})
		return
	}
	for _, op := range ops {
		if p.Scheduling != nil && op.InstanceID == p.Scheduling.InstanceID && op.State == "committed" && op.After.PolicyRevision == revision {
			c.Header("Cache-Control", "no-store")
			c.JSON(200, gin.H{"policy": op.After.ActivePolicy, "policy_revision": revision, "instance_id": op.InstanceID})
			return
		}
	}
	c.JSON(404, gin.H{"error": "revision_not_found"})
}

func (h *Handler) GetPoolSchedulingMetrics(c *gin.Context) {
	if h.authManager == nil {
		c.JSON(503, gin.H{"error": "pool_state_unavailable"})
		return
	}
	view, ok := h.authManager.PoolSchedulingView(c.Param("id"))
	if !ok {
		c.JSON(404, gin.H{"error": "pool_not_found"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(200, view.Metrics)
}

func (h *Handler) GetPoolSchedulingDecisions(c *gin.Context) {
	if h.authManager == nil {
		c.JSON(503, gin.H{"error": "pool_state_unavailable"})
		return
	}
	view, ok := h.authManager.PoolSchedulingView(c.Param("id"))
	if !ok {
		c.JSON(404, gin.H{"error": "pool_not_found"})
		return
	}
	cursor := uint64(0)
	if value := c.Query("cursor"); value != "" {
		var err error
		cursor, err = strconv.ParseUint(value, 10, 64)
		if err != nil {
			c.JSON(400, gin.H{"error": "invalid_cursor"})
			return
		}
	}
	items := view.Recent[:0:0]
	next := cursor
	for _, item := range view.Recent {
		if item.ID <= cursor {
			continue
		}
		next = item.ID
		if model := c.Query("model"); model != "" && item.Model != model {
			continue
		}
		items = append(items, item)
		if len(items) == 50 {
			break
		}
	}
	gap := cursor > 0 && len(view.Recent) > 0 && cursor+1 < view.Recent[0].ID
	c.Header("Cache-Control", "no-store")
	c.JSON(200, gin.H{"items": items, "next_cursor": next, "gap": gap, "epoch": view.Metrics.Since, "policy_revision": view.EffectiveRevision})
}
