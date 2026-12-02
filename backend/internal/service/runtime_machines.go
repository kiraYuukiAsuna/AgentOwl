package service

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"time"

	"agentowl/backend/internal/runner"
	"github.com/jackc/pgx/v5"
)

type runtimeMachineClient struct {
	machine Data
	client  *runner.Client
}

func (s *Service) RuntimeMachineSecret(ctx context.Context, id string) (Data, Data, error) {
	return s.config(ctx, s.DB, id, "runtime-machines")
}

// bootstrapRuntimeMachine runs only with first-administrator initialization.
func (s *Service) bootstrapRuntimeMachine(ctx context.Context, tx pgx.Tx) error {
	id := s.Config.BootstrapRuntimeMachineID
	if id == "" {
		return nil
	}
	if len(s.Config.BootstrapRuntimeToken) < 32 || len(s.Config.BootstrapRuntimeCallbackToken) < 32 {
		return errors.New("local runtime bootstrap requires service and callback tokens of at least 32 characters")
	}
	data := Data{"name": "本机", "base_url": "http://runner-controller:8090", "callback_base_url": "http://api:8081", "status": "active", "scheduling_weight": 1, "allowed_images": []string{}}
	encrypted, err := s.Vault.Seal(JSON(Data{"token": s.Config.BootstrapRuntimeToken, "callback_token": s.Config.BootstrapRuntimeCallbackToken}), []byte("runtime-machines:"+id))
	if err != nil {
		return err
	}
	// An existing machine pool is managed by the administrator.
	_, err = tx.Exec(ctx, `WITH inserted AS (
 INSERT INTO configs(id,kind,name,data,secrets)
 SELECT $1,'runtime-machines','本机',$2,$3
 WHERE NOT EXISTS (SELECT 1 FROM configs WHERE kind='runtime-machines')
 ON CONFLICT DO NOTHING RETURNING id,version,data
 ) INSERT INTO config_versions(config_id,version,data,actor_id)
 SELECT id,version,data,'bootstrap' FROM inserted`, id, JSON(data), encrypted)
	return err
}

func (s *Service) runnerForAttempt(ctx context.Context, attempt Data) (RunnerAPI, Data, error) {
	if machineID := Str(attempt, "runtime_machine_id"); machineID != "" {
		machine, secret, err := s.config(ctx, s.DB, machineID, "runtime-machines")
		if err != nil {
			return nil, nil, err
		}
		token := Str(secret, "token")
		if token == "" {
			return nil, nil, Fail(503, "runtime_machine_unavailable", "Runtime Machine 未配置访问令牌")
		}
		return runner.NewClient(Str(machine, "base_url"), token, nil), machine, nil
	}
	return nil, nil, Fail(503, "runtime_machine_unbound", "运行未绑定 Runtime Machine")
}

func (s *Service) CheckRunMachine(ctx context.Context, runID, machineID string) error {
	if !validID(runID) || !validID(machineID) {
		return Forbidden
	}
	var allowed bool
	if err := s.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM run_attempts WHERE id=$1 AND runtime_machine_id=$2)`, runID, machineID).Scan(&allowed); err != nil {
		return err
	}
	if !allowed {
		return Forbidden
	}
	return nil
}

func (s *Service) runtimeMachineCapabilities(ctx context.Context, id string) (Data, error) {
	machine, secret, err := s.config(ctx, s.DB, id, "runtime-machines")
	if err != nil {
		return nil, err
	}
	token := Str(secret, "token")
	if token == "" {
		return Data{"id": Str(machine, "id"), "name": Str(machine, "name"), "status": fallback(Str(machine, "status"), "active"), "reachable": false, "ready": false, "error": "缺少 Runtime Machine 令牌"}, nil
	}
	client := runner.NewClient(Str(machine, "base_url"), token, nil)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	caps, err := client.Capabilities(ctx)
	if err != nil {
		return Data{"id": Str(machine, "id"), "name": Str(machine, "name"), "status": fallback(Str(machine, "status"), "active"), "reachable": false, "ready": false, "error": "暂时无法连接执行器，请检查服务状态"}, nil
	}
	result := decodeData(caps)
	if caps.ContextManifestVersion < 2 {
		result["ready"] = false
		result["error"] = "请升级 Runtime Machine 以支持当前任务上下文"
	}
	result["id"] = Str(machine, "id")
	result["name"] = Str(machine, "name")
	result["status"] = fallback(Str(machine, "status"), "active")
	result["labels"] = Object(machine, "labels")
	result["base_url"] = Str(machine, "base_url")
	return result, nil
}

func (s *Service) runtimeMachines(ctx context.Context) ([]Data, error) {
	rows, err := many(ctx, s.DB, "SELECT to_jsonb(c) FROM configs c WHERE kind='runtime-machines' ORDER BY c.name")
	if err != nil {
		return nil, err
	}
	out := make([]Data, 0, len(rows))
	for _, row := range rows {
		out = append(out, configPublic(row))
	}
	return out, nil
}

func (s *Service) runtimeMachineClients(ctx context.Context) ([]runtimeMachineClient, error) {
	machines, err := s.runtimeMachines(ctx)
	if err != nil {
		return nil, err
	}
	clients := make([]runtimeMachineClient, 0, len(machines))
	for _, machine := range machines {
		if fallback(Str(machine, "status"), "active") == "disabled" {
			continue
		}
		_, secret, err := s.config(ctx, s.DB, Str(machine, "id"), "runtime-machines")
		if err != nil {
			return nil, err
		}
		token := Str(secret, "token")
		if token == "" {
			continue
		}
		clients = append(clients, runtimeMachineClient{machine: machine, client: runner.NewClient(Str(machine, "base_url"), token, &http.Client{Timeout: 30 * time.Second})})
	}
	sort.SliceStable(clients, func(i, j int) bool {
		left, right := Num(clients[i].machine, "scheduling_weight"), Num(clients[j].machine, "scheduling_weight")
		if left == right {
			return Str(clients[i].machine, "name") < Str(clients[j].machine, "name")
		}
		return left > right
	})
	return clients, nil
}

func imageAllowedOnMachine(machine Data, image string) bool {
	allowed := Strings(machine, "allowed_images")
	return len(allowed) == 0 || contains(allowed, image)
}

func (s *Service) pickRuntimeMachine(ctx context.Context, spec runner.RunSpec) (runtimeMachineClient, error) {
	clients, err := s.runtimeMachineClients(ctx)
	if err != nil {
		return runtimeMachineClient{}, err
	}
	outdated, compatible := false, false
	for _, candidate := range clients {
		if status := fallback(Str(candidate.machine, "status"), "active"); status == "draining" {
			continue
		}
		if !imageAllowedOnMachine(candidate.machine, spec.Image) {
			continue
		}
		caps, err := candidate.client.Capabilities(ctx)
		if err != nil || !caps.Ready {
			continue
		}
		if spec.TaskInputProtocol > 0 && (!caps.TaskInputReceipts || !caps.ContextRefPages) {
			continue
		}
		if spec.ContextManifest.Version >= 2 && caps.ContextManifestVersion < 2 {
			outdated = true
			continue
		}
		compatible = true
		if caps.ResourceLimits != "" && spec.ResourceLimits != "" && caps.ResourceLimits != spec.ResourceLimits {
			continue
		}
		if caps.MaxConcurrent > 0 && caps.ActiveRuns >= caps.MaxConcurrent {
			continue
		}
		return candidate, nil
	}
	if outdated && !compatible {
		return runtimeMachineClient{}, Fail(503, "runtime_context_unsupported", "请升级 Runtime Machine 以支持当前任务上下文")
	}
	return runtimeMachineClient{}, Fail(503, "runtime_machine_unavailable", "当前没有可用的 Runtime Machine")
}

func (s *Service) runtimeMachineCapabilitySummary(ctx context.Context) Data {
	clients, err := s.runtimeMachineClients(ctx)
	if err != nil || len(clients) == 0 {
		return Data{"reachable": false, "ready": false, "error": "执行器尚未连接"}
	}
	items := []Data{}
	ready := false
	supportsResourceLimits := false
	for _, machine := range clients {
		entry, err := s.runtimeMachineCapabilities(ctx, Str(machine.machine, "id"))
		if err != nil {
			return nil
		}
		ready = ready || Bool(entry, "ready")
		supportsResourceLimits = supportsResourceLimits || Bool(entry, "supports_resource_limits")
		items = append(items, entry)
	}
	return Data{"reachable": true, "ready": ready, "supports_resource_limits": supportsResourceLimits, "machines": items, "source": "pool"}
}
