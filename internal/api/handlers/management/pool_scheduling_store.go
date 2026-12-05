package management

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"gopkg.in/yaml.v3"
)

const (
	poolAuditMaxRecords     = 10000
	poolAuditMaxBytes       = 64 * 1024 * 1024
	poolAuditMaxRecordBytes = 2 * 1024 * 1024
)

// A prepared operation is durable before replacing the authoritative config.
// It contains policies, never the enclosing configuration or credential secrets.
type poolSchedulingOperation struct {
	ID         string                 `yaml:"id" json:"operation_id"`
	PoolID     string                 `yaml:"pool-id" json:"pool_id"`
	InstanceID string                 `yaml:"instance-id" json:"instance_id"`
	Kind       string                 `yaml:"kind" json:"kind"`
	Digest     string                 `yaml:"digest" json:"-"`
	State      string                 `yaml:"state" json:"state"`
	CreatedAt  time.Time              `yaml:"created-at" json:"created_at"`
	Before     *config.PoolScheduling `yaml:"before,omitempty" json:"-"`
	After      config.PoolScheduling  `yaml:"after" json:"scheduling"`
}

func writePoolAtomic(path string, data []byte, mode os.FileMode) (err error) {
	dir := filepath.Dir(path)
	f, errCreate := os.CreateTemp(dir, ".pool-commit-*")
	if errCreate != nil {
		return errCreate
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if err = f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if _, err = f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		return err
	}
	parent, errOpen := os.Open(dir)
	if errOpen != nil {
		return errOpen
	}
	err = parent.Sync()
	errClose := parent.Close()
	if err == nil {
		err = errClose
	}
	return err
}

func (h *Handler) poolOperationDirectory(id string, create bool) (string, error) {
	path, err := filepath.EvalSymlinks(h.configFilePath)
	if err != nil {
		return "", err
	}
	if !config.ValidPoolID(id) {
		return "", fmt.Errorf("invalid pool ID")
	}
	dir := filepath.Join(filepath.Dir(path), ".pool-scheduling", id)
	if create {
		if err = os.MkdirAll(dir, 0700); err != nil {
			return "", err
		}
	}
	return dir, nil
}

func (h *Handler) writePoolOperation(op poolSchedulingOperation) error {
	dir, err := h.poolOperationDirectory(op.PoolID, true)
	if err != nil {
		return err
	}
	data, errMarshal := yaml.Marshal(op)
	if errMarshal != nil {
		return errMarshal
	}
	if len(data) > poolAuditMaxRecordBytes {
		return fmt.Errorf("audit record exceeds limit")
	}
	entries, errEntries := os.ReadDir(dir)
	if errEntries != nil {
		return errEntries
	}
	var total int64
	for _, entry := range entries {
		if entry.Name() == op.ID+".yaml" {
			continue
		}
		info, errStat := entry.Info()
		if errStat != nil {
			return errStat
		}
		total += info.Size()
	}
	if total+int64(len(data)) > poolAuditMaxBytes {
		return fmt.Errorf("audit capacity exceeded")
	}
	return writePoolAtomic(filepath.Join(dir, op.ID+".yaml"), data, 0600)
}

func (h *Handler) readPoolOperation(poolID, id string) (*poolSchedulingOperation, error) {
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.String() != id {
		return nil, fmt.Errorf("invalid operation ID")
	}
	dir, err := h.poolOperationDirectory(poolID, false)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(dir, id+".yaml"))
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, poolAuditMaxRecordBytes+1))
	errClose := f.Close()
	if err != nil {
		return nil, err
	}
	if errClose != nil {
		return nil, errClose
	}
	if len(data) > poolAuditMaxRecordBytes {
		return nil, fmt.Errorf("audit record exceeds limit")
	}
	var op poolSchedulingOperation
	if err = yaml.Unmarshal(data, &op); err != nil {
		return nil, err
	}
	if op.ID != id || op.PoolID != poolID {
		return nil, fmt.Errorf("invalid audit identity")
	}
	return &op, nil
}

func (h *Handler) poolOperations(id string) ([]poolSchedulingOperation, error) {
	dir, err := h.poolOperationDirectory(id, false)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return []poolSchedulingOperation{}, nil
	}
	if err != nil {
		return nil, err
	}
	if len(entries) > poolAuditMaxRecords+10 {
		return nil, fmt.Errorf("audit capacity exceeded")
	}
	var total int64
	operations := []poolSchedulingOperation{}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".yaml" {
			continue
		}
		info, errStat := entry.Info()
		if errStat != nil {
			return nil, errStat
		}
		total += info.Size()
		if total > poolAuditMaxBytes {
			return nil, fmt.Errorf("audit capacity exceeded")
		}
		key := entry.Name()[:len(entry.Name())-5]
		op, errRead := h.readPoolOperation(id, key)
		if errRead != nil {
			return nil, errRead
		}
		if op.PoolID == id {
			operations = append(operations, *op)
		}
	}
	sort.Slice(operations, func(i, j int) bool { return operations[i].CreatedAt.After(operations[j].CreatedAt) })
	return operations, nil
}

func poolContentDigest(value any) string {
	data, _ := yaml.Marshal(value)
	sum := sha256.Sum256(data)
	return fmt.Sprintf("%x", sum)
}

func (h *Handler) schedulingETag(p config.AccountPool) string {
	type member struct {
		Ref      string
		Epoch    uint64
		Disabled bool
	}
	members := []member{}
	if h.authManager != nil {
		for _, a := range h.authManager.List() {
			if a.AccountPoolID() == p.ID {
				members = append(members, member{Ref: a.ID, Epoch: a.RegistrationEpoch, Disabled: a.Disabled})
			}
		}
	}
	sort.Slice(members, func(i, j int) bool { return members[i].Ref < members[j].Ref })
	return configV8ETag(poolContentDigest(struct {
		Pool    config.AccountPool
		Members []member
	}{p, members}))
}

func (h *Handler) readPoolConfig(id string) (*config.Config, config.AccountPool, []byte, error) {
	data, err := os.ReadFile(h.configFilePath)
	if err != nil {
		return nil, config.AccountPool{}, nil, err
	}
	cfg, errParse := config.ParseConfigBytes(data)
	if errParse != nil {
		return nil, config.AccountPool{}, nil, errParse
	}
	p, ok := cfg.AccountPool(id)
	if !ok {
		return cfg, p, data, os.ErrNotExist
	}
	return cfg, p, data, nil
}

func poolConfigBytes(raw []byte, id string, next config.PoolScheduling) ([]byte, *config.Config, error) {
	normalized, _, err := config.NormalizeConfigLayout(raw, true)
	if err != nil {
		return nil, nil, err
	}
	var doc yaml.Node
	if err = yaml.Unmarshal(normalized, &doc); err != nil {
		return nil, nil, err
	}
	pools := configV8Node(doc.Content[0], []string{"routing", "account-pools", "pools"})
	if pools == nil {
		return nil, nil, fmt.Errorf("pool not found")
	}
	found := false
	for _, node := range pools.Content {
		key := configV8Node(node, []string{"id"})
		if key == nil || key.Value != id {
			continue
		}
		deleteConfigV8Path(node, []string{"strategy"})
		var value yaml.Node
		if err = value.Encode(next); err != nil {
			return nil, nil, err
		}
		current := configV8Node(node, []string{"scheduling"})
		if current != nil {
			*current = value
		} else {
			node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "scheduling"}, &value)
		}
		found = true
		break
	}
	if !found {
		return nil, nil, fmt.Errorf("pool not found")
	}
	config.NormalizeCollectionNodeStyles(doc.Content[0])
	data, errMarshal := yaml.Marshal(&doc)
	if errMarshal != nil {
		return nil, nil, errMarshal
	}
	cfg, errParse := config.ParseConfigBytes(data)
	if errParse != nil {
		return nil, nil, errParse
	}
	if err = config.ValidateV8Config(data); err != nil {
		return nil, nil, err
	}
	return data, cfg, nil
}

// Pin API-key identities in the same atomic config commit as the first policy.
// The existing opaque auth ID is reused so references do not change at migration.
func (h *Handler) pinPoolSchedulingIdentities(raw []byte, id string) ([]byte, error) {
	normalized, _, err := config.NormalizeConfigLayout(raw, true)
	if err != nil {
		return nil, err
	}
	var doc yaml.Node
	if err = yaml.Unmarshal(normalized, &doc); err != nil {
		return nil, err
	}
	h.injectV8APIKeyAuthIndexesLocked(doc.Content[0], normalized)
	identities := map[string]string{}
	for _, a := range h.authManager.List() {
		if a.AccountPoolID() == id {
			identities[a.EnsureIndex()] = a.ID
		}
	}
	var visit func(*yaml.Node)
	visit = func(node *yaml.Node) {
		if node.Kind == yaml.MappingNode {
			index := configV8Node(node, []string{"auth_index"})
			if index != nil {
				if identity := identities[index.Value]; identity != "" && configV8Node(node, []string{"scheduling-id"}) == nil {
					node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "scheduling-id"}, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: identity})
				}
			}
			deleteConfigV8Path(node, []string{"auth_index"})
		}
		for _, child := range node.Content {
			visit(child)
		}
	}
	if keys := configV8Node(doc.Content[0], []string{"api-keys"}); keys != nil {
		visit(keys)
	}
	return yaml.Marshal(&doc)
}
