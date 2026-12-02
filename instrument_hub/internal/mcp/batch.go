package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// 本文件是 Batch Plan DSL v1 的**解释执行**。
//
// 与 Python 服务的语义差异（必须在工具描述与 docs 里说清，不要假装一致）：
//
// Python 的 batch 把整批作为**一个** executor job 提交，BUSY 在整批期间保持，
// 进程内其它调用拿到 device_busy 而不会插进扫频中间。Go hub **没有** batch job
// API：每次 hub.Execute 各自取该设备的 rt.lock，于是叶子之间**可能**被 UI /
// 其它 agent / 另一个 MCP 调用插入。
//
// 这是刻意不改 hub 的结果（本包无权改 internal/hub，且"批量 job"是一个跨层语义，
// 不该由一个 MCP 适配层偷偷实现）。实际影响：扫频期间别的写入能改频率，
// 读数仍合法但"整段扫频来自同一组设定"不再有保证。工具描述里已明说。
//
// 仍然保留的语义：
//   - preflight 失败 → 一次仪器调用都不发生；
//   - 叶子顺序执行、失败时**部分结果全部返回**（副作用已发生，隐瞒更糟）；
//   - deadline 只在叶子开始前检查（已启动的叶子允许自然结束）；
//   - capture 以事件日志返回（foreach 同名变量多轮共存）。

// batchRun 是执行摘要（可 JSON 序列化）。
type batchRun struct {
	OK                bool             `json:"ok"`
	Status            string           `json:"status"`
	Completed         bool             `json:"completed"`
	PlanVersion       int              `json:"plan_version"`
	OnError           string           `json:"on_error"`
	DeclaredLeafCount int              `json:"declared_leaf_count"`
	LeafCount         int              `json:"leaf_count"`
	SuccessCount      int              `json:"success_count"`
	FailureCount      int              `json:"failure_count"`
	FailedStep        map[string]any   `json:"failed_step,omitempty"`
	DurationMS        int64            `json:"duration_ms"`
	LeafResults       []map[string]any `json:"leaf_results"`
	CaptureLog        []map[string]any `json:"capture_log"`
	Warnings          []string         `json:"warnings,omitempty"`
	Note              string           `json:"note,omitempty"`
}

// batchEnv 是展开时的变量环境。
type batchEnv map[string]any

type expandedLeaf struct {
	path string
	step map[string]any
	env  batchEnv
}

// expandLeaves 按执行次序展开叶子；foreach 在这里展开（数量已被 preflight 卡住）。
func expandLeaves(steps []any, path string, env batchEnv) []expandedLeaf {
	var out []expandedLeaf
	for i, rawStep := range steps {
		step, ok := rawStep.(map[string]any)
		if !ok {
			continue
		}
		sp := fmt.Sprintf("%s/steps/%d", path, i)
		if _, hasOp := step["op"]; hasOp {
			out = append(out, expandedLeaf{path: sp, step: step, env: env})
			continue
		}
		spec, hasForeach := step["foreach"].(map[string]any)
		if !hasForeach {
			continue
		}
		varName, _ := spec["var"].(string)
		values, _ := spec["values"].([]any)
		body, _ := step["steps"].([]any)
		for k, value := range values {
			child := make(batchEnv, len(env)+1)
			for key, v := range env {
				child[key] = v
			}
			if varName != "" {
				child[varName] = value
			}
			out = append(out, expandLeaves(body, fmt.Sprintf("%s/iterations/%d", sp, k), child)...)
		}
	}
	return out
}

// resolveArgs 把 {"$var":...} 换成真实值。
func resolveArgs(node any, env batchEnv, path string) (any, []string) {
	if isVarRef(node) {
		name, _ := node.(map[string]any)[varKey].(string)
		value, ok := env[name]
		if !ok {
			return nil, []string{fmt.Sprintf("%s: variable %q is not visible at execution time", path, name)}
		}
		return value, nil
	}
	switch v := node.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		var errs []string
		for key, item := range v {
			value, e := resolveArgs(item, env, path+"/"+key)
			errs = append(errs, e...)
			out[key] = value
		}
		return out, errs
	case []any:
		out := make([]any, 0, len(v))
		var errs []string
		for i, item := range v {
			value, e := resolveArgs(item, env, fmt.Sprintf("%s/%d", path, i))
			errs = append(errs, e...)
			out = append(out, value)
		}
		return out, errs
	}
	return node, nil
}

// runBatch 执行一份已通过 preflight 的 plan。
func (s *Server) runBatch(ctx context.Context, actor string, plan *validatedPlan) *batchRun {
	started := time.Now()
	leaves := expandLeaves(plan.Steps, "", batchEnv{})
	run := &batchRun{
		Status: "completed", PlanVersion: PLAN_VERSION, OnError: plan.OnError,
		DeclaredLeafCount: plan.LeafCount, LeafResults: []map[string]any{}, CaptureLog: []map[string]any{},
	}
	var failed map[string]any
	success := 0

	for _, leaf := range leaves {
		// deadline 只在叶子开始前检查：已启动的叶子允许自然结束（底层调用无法安全中断）。
		if plan.ExecutionDeadline > 0 && time.Since(started).Seconds() >= plan.ExecutionDeadline {
			run.Status = "deadline_reached"
			break
		}
		if len(run.LeafResults) >= plan.MaxLeafSteps {
			run.Status = "max_leaf_steps_reached"
			break
		}
		opID, _ := leaf.step["op"].(string)
		resolved, errs := resolveArgs(leaf.step["args"], leaf.env, leaf.path+"/args")
		if len(errs) > 0 {
			run.LeafResults = append(run.LeafResults, map[string]any{
				"path": leaf.path, "op": opID, "ok": false,
				"error_type": "unresolved_variable", "error": joinStrings(errs),
			})
			failed = map[string]any{"path": leaf.path, "op": opID, "error_type": "unresolved_variable"}
			if plan.OnError == "stop" {
				run.Status = "stopped_on_error"
				break
			}
			continue
		}
		args, ok := resolved.(map[string]any)
		if !ok {
			args = map[string]any{}
		}
		// batch 叶子不接受 args.lease：每片各取一次会把上一片刚拿到的 token 顶掉
		// （同 actor 重复 Acquire 会 supersede 自己），扫频会在第二片 fencing_failed。
		if _, bad := args["lease"]; bad {
			run.LeafResults = append(run.LeafResults, map[string]any{
				"path": leaf.path, "op": opID, "ok": false, "error_type": "lease_not_allowed_in_batch",
				"error": "args.lease is not supported inside instr_batch: acquire one lease first, then pass " +
					"lease_id + fencing_token in every write leaf",
			})
			failed = map[string]any{"path": leaf.path, "op": opID, "error_type": "lease_not_allowed_in_batch"}
			if plan.OnError == "stop" {
				run.Status = "stopped_on_error"
				break
			}
			continue
		}

		cat := buildCatalog(s.hub.Instruments())
		ref, found := cat.findOp(opID)
		if !found {
			// preflight 已查过；走到这里说明能力在运行期变了（插件重启/远程断开）。
			run.LeafResults = append(run.LeafResults, map[string]any{
				"path": leaf.path, "op": opID, "ok": false, "error_type": "unknown_operation",
				"error": "operation is no longer registered (plugin restarted or remote disconnected?)",
			})
			failed = map[string]any{"path": leaf.path, "op": opID, "error_type": "unknown_operation"}
			if plan.OnError == "stop" {
				run.Status = "stopped_on_error"
				break
			}
			continue
		}

		leafStart := time.Now()
		result, _, errPayload := s.executeOne(ctx, actor, ref, args)
		elapsed := time.Since(leafStart).Milliseconds()
		if result == nil {
			record := map[string]any{
				"path": leaf.path, "op": opID, "ok": false, "elapsed_ms": elapsed,
				"error_type": errPayload["error_type"], "error": errPayload["error"],
			}
			if hint, _ := errPayload["hint"].(string); hint != "" {
				record["hint"] = hint
			}
			run.LeafResults = append(run.LeafResults, record)
			if failed == nil {
				failed = map[string]any{"path": leaf.path, "op": opID, "error_type": errPayload["error_type"]}
			}
			if plan.OnError == "stop" {
				run.Status = "stopped_on_error"
				break
			}
			continue
		}
		success++
		record := map[string]any{
			"path": leaf.path, "op": opID, "ok": true, "elapsed_ms": elapsed,
			"result": result.Result,
		}
		run.LeafResults = append(run.LeafResults, record)

		// capture：整 result 或 RFC 6901 pointer；pointer 取不到就是明确的叶子失败。
		cap, hasCap := leaf.step["capture"].(map[string]any)
		if !hasCap {
			continue
		}
		name, _ := cap["var"].(string)
		var value any = result.Result
		if pointer, hasPointer := cap["pointer"].(string); hasPointer {
			resolved, found := resolvePointer(result.Result, pointer)
			if !found {
				record["ok"] = false
				record["error_type"] = "capture_pointer_not_found"
				record["error"] = fmt.Sprintf("capture pointer %q does not exist in result", pointer)
				if failed == nil {
					failed = map[string]any{"path": leaf.path, "op": opID, "error_type": "capture_pointer_not_found"}
				}
				if plan.OnError == "stop" {
					run.Status = "stopped_on_error"
					break
				}
				continue
			}
			value = resolved
		}
		leaf.env[name] = value
		bindings := make(map[string]any, len(leaf.env))
		for key, v := range leaf.env {
			if key != name {
				bindings[key] = v
			}
		}
		run.CaptureLog = append(run.CaptureLog, map[string]any{
			"path": leaf.path, "bindings": bindings, "var": name, "value": value,
		})
	}

	run.LeafCount = len(run.LeafResults)
	run.SuccessCount = success
	run.FailureCount = run.LeafCount - success
	run.FailedStep = failed
	run.Completed = run.Status == "completed" && failed == nil
	run.OK = run.Completed
	run.DurationMS = time.Since(started).Milliseconds()
	run.Note = "Leaves run sequentially with the hub's normal per-call device locking: unlike the Python " +
		"server's single batch job, other clients can interleave between leaves (the hub exposes no batch " +
		"job API). Partial results are always returned; instrument-side effects of completed leaves are real."
	return run
}

// toolBatch 是 instr_batch 的入口：preflight → 执行 → 摘要。
func (s *Server) toolBatch(ctx context.Context, actor string, args map[string]any) map[string]any {
	rawPlan, ok := args["plan"]
	if !ok || rawPlan == nil {
		return errorPayload("param_validation", "plan is required", "pass plan={plan_version:1, steps:[...], ...}")
	}
	if _, isString := rawPlan.(string); isString {
		// 兼容把 plan 当 JSON 字符串发来的客户端。
		decoded, err := decodePlanString(rawPlan.(string))
		if err != nil {
			return errorPayload("param_validation", "plan string is not valid JSON: "+err.Error(), "")
		}
		rawPlan = decoded
	}
	cat := buildCatalog(s.hub.Instruments())
	plan, issues := validatePlan(rawPlan, func(id string) bool {
		_, found := cat.findOps(id)
		return found
	})
	if len(issues) > 0 {
		payload := errorPayload("plan_validation",
			"plan failed preflight (structure / operation existence / scope / size); NO instrument operation was executed",
			"fix the issues below and resubmit; the same plan shape works on the Python server")
		payload["issues"] = issues
		return payload
	}
	run := s.runBatch(ctx, actor, plan)
	return map[string]any{
		"ok": run.OK, "status": run.Status, "completed": run.Completed,
		"plan_version": run.PlanVersion, "on_error": run.OnError,
		"declared_leaf_count": run.DeclaredLeafCount, "leaf_count": run.LeafCount,
		"success_count": run.SuccessCount, "failure_count": run.FailureCount,
		"failed_step": run.FailedStep, "duration_ms": run.DurationMS,
		"leaf_results": run.LeafResults, "capture_log": run.CaptureLog,
		"warnings": run.Warnings, "note": run.Note,
	}
}

// decodePlanString 解一个以 JSON 字符串形式传来的 plan（部分客户端会这样发）。
func decodePlanString(raw string) (any, error) {
	var decoded any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		return nil, err
	}
	return decoded, nil
}

// findOps 是 catalog.findOp 的布尔包装（preflight 只需要存在性）。
func (c *catalog) findOps(id string) (opRef, bool) { return c.findOp(id) }

// joinStrings 用 "; " 连接多条解析期错误（与 Python 版的 "\"; \".join 对齐）。
func joinStrings(parts []string) string { return strings.Join(parts, "; ") }
