package mcp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/alwaysmy/instrumentHub/internal/hub"
	"github.com/alwaysmy/instrumentHub/internal/model"
	"github.com/alwaysmy/instrumentHub/internal/plugin"
)

// 本文件是 5 个 compact 工具的实现。
//
// 纪律：这里**只做参数整理与错误翻译**。租约/fencing/confirm/human_only/幂等
// 全部由 hub.Execute 裁决——本包一旦自己判一遍，就会出现"REST 与 MCP 行为不一致"
// 这类最难查的缺陷（design doc 的 Spike 5 就是为这个设的）。

// Server 是一个 MCP 端点实例。
type Server struct {
	hub     *hub.Hub
	version string
}

// New 构造端点。version 由调用方给出（与 /health 的 version 保持一致）。
func New(h *hub.Hub, version string) *Server {
	if version == "" {
		version = "0.2.0"
	}
	return &Server{hub: h, version: version}
}

// Version 返回对外播报的版本。
func (s *Server) Version() string { return s.version }

// callTool 执行一次工具调用，返回写入 content[0].text 的 JSON 文本。
//
// isError 只在 payload.ok=false 时为 true：MCP 的 isError 是"工具执行失败"，
// 业务性拒绝（租约没取、confirm 没给）也是失败，必须让客户端看得见。
func (s *Server) callTool(ctx context.Context, actor, name string, args map[string]any) (text string, isError bool) {
	var payload map[string]any
	switch name {
	case "instr_devices":
		payload = s.toolDevices(ctx, args)
	case "instr_search":
		payload = s.toolSearch(args)
	case "instr_describe":
		payload = s.toolDescribe(args)
	case "instr_call":
		payload = s.toolCall(ctx, actor, args)
	case "instr_batch":
		payload = s.toolBatch(ctx, actor, args)
	default:
		payload = errorPayload("unknown_tool", fmt.Sprintf("unknown tool %q; use instr_devices/instr_search/instr_describe/instr_call/instr_batch", name), "call tools/list to see the 5 available tools")
	}
	ok, _ := payload["ok"].(bool)
	return encodeWithActor(actor, payload), !ok
}

// encodeWithActor 把 actor 放在返回 JSON 的**第一个**字段（给人一眼看到"谁做的"）。
//
// 为什么不用结构体：5 个工具的返回体各不相同，用结构体会逼出一堆近似的类型；
// 而 map 的编码顺序不稳定，actor 会随机出现。折中做法是编码后手工拼前缀。
func encodeWithActor(actor string, payload map[string]any) string {
	actorJSON, _ := json.Marshal(actor)
	sourceJSON, _ := json.Marshal(ActorSource(actor))
	data, err := json.Marshal(payload)
	if err != nil {
		// 结果里出现不可编码的值（如 NaN）时退化成错误体，绝不返回半截 JSON。
		fallback, _ := json.Marshal(map[string]any{
			"actor": actor, "ok": false, "error_type": "internal_error",
			"error": "result is not JSON-encodable: " + err.Error(),
		})
		return string(fallback)
	}
	if len(data) < 2 || data[0] != '{' {
		return string(data)
	}
	// actor_source 紧跟 actor：derived=从会话头推导、header=调用方显式给出、
	// default=没识别出来（此时 actor 是 "agent"，调用方应补 X-InstrumentHub-Actor）。
	return `{"actor":` + string(actorJSON) + `,"actor_source":` + string(sourceJSON) + `,` + string(data[1:])
}

func errorPayload(errorType, message, hint string) map[string]any {
	out := map[string]any{"ok": false, "error_type": errorType, "error": message}
	if hint != "" {
		out["hint"] = hint
	}
	return out
}

// ---------------- instr_devices ----------------

func (s *Server) toolDevices(ctx context.Context, args map[string]any) map[string]any {
	full := argBool(args, "full")
	cat := buildCatalog(s.hub.Instruments())
	devices := make([]map[string]any, 0, len(cat.Instruments))
	for _, inst := range cat.Instruments {
		entry := inst.summary()
		if full && inst.Reachable {
			// 只对**可达**设备做状态刷新：离线设备的 ReadState 只会返回离线原因，
			// 而每次读都要付一次设备/对端往返的代价。
			if state, ok := s.hub.State(inst.ID); ok {
				entry["state"] = compactState(state)
			}
		}
		devices = append(devices, entry)
	}
	mode := "cached"
	hint := "Cached view: this is the hub's instrument table, no network scan and no device I/O. " +
		"Call instr_devices(full=true) to also re-read state from every reachable instrument."
	if full {
		mode = "refreshed"
		hint = "State was re-read for reachable instruments (still not a network scan). Offline instruments " +
			"report only their offline reason; check each field's quality before trusting a value."
	}
	payload := map[string]any{
		"ok": true, "mode": mode, "count": len(devices), "devices": devices,
		"scanned": false, "full": full, "hint": hint,
	}
	return payload
}

// compactState 把字段状态压成 {value, quality, committed_at}（含完整 FieldState 太啰嗦）。
func compactState(state map[string]model.FieldState) map[string]any {
	out := make(map[string]any, len(state))
	for key, field := range state {
		out[key] = map[string]any{
			"value":        field.Value,
			"quality":      field.Quality,
			"committed_at": field.CommittedAt,
		}
	}
	return out
}

// ---------------- instr_search ----------------

func (s *Server) toolSearch(args map[string]any) map[string]any {
	query := argString(args, "query")
	device := argString(args, "device")
	limit := argInt(args, "limit", 8)
	if limit < 1 || limit > maxSearchLimit {
		return errorPayload("param_validation", fmt.Sprintf("limit must be within 1-%d, got %d", maxSearchLimit, limit),
			"omit limit to use the default 8")
	}
	cat := buildCatalog(s.hub.Instruments())
	if strings.TrimSpace(query) == "" {
		// 空查询 = 能力目录（按仪器分组，只给 id）：模型不知道词汇时唯一的入口。
		groups := make(map[string][]string, len(cat.Instruments))
		total := 0
		for _, inst := range cat.Instruments {
			ids := make([]string, 0, len(inst.Operations))
			for _, op := range inst.Operations {
				ids = append(ids, inst.ID+"."+op.ID)
			}
			if device != "" && inst.ID != device {
				continue
			}
			groups[inst.ID] = ids
			total += len(ids)
		}
		return map[string]any{
			"ok": true, "mode": "catalog", "query": "", "device": device,
			"count": total, "devices": groups,
			"hint": "This is the full catalog (ids only). Use instr_describe to get a schema, " +
				"or pass a query to rank by keywords.",
		}
	}
	hits := cat.search(query, device, limit)
	results := make([]map[string]any, 0, len(hits))
	for _, ref := range hits {
		results = append(results, map[string]any{
			"id": ref.Instrument.ID + "." + ref.Op.ID, "instrument": ref.Instrument.ID,
			"op": ref.Op.ID, "label": ref.Op.Label, "risk": ref.Op.Risk,
			"requires_confirm": ref.Op.Confirm, "human_only": ref.Op.HumanOnly,
			"summary": oneLine(ref.Op.Description),
		})
	}
	payload := map[string]any{
		"ok": true, "query": query, "device": device, "count": len(results), "results": results,
	}
	if len(results) == 0 {
		payload["hint"] = "No match. Try instr_search with an empty query to list the whole catalog, " +
			"or use another keyword / instrument id."
	}
	return payload
}

// ---------------- instr_describe ----------------

func (s *Server) toolDescribe(args map[string]any) map[string]any {
	wanted := argStringList(args, "ids")
	if len(wanted) == 0 {
		return errorPayload("param_validation", "ids must not be empty", "pass \"<instrument>.<op>\" or an instrument id")
	}
	if len(wanted) > 8 {
		return errorPayload("param_validation", fmt.Sprintf("at most 8 ids per call, got %d", len(wanted)), "")
	}
	cat := buildCatalog(s.hub.Instruments())
	operations := make([]map[string]any, 0, len(wanted))
	instruments := make([]map[string]any, 0, len(wanted))
	missing := make([]string, 0)
	seenInstrument := map[string]bool{}
	for _, key := range wanted {
		if ref, ok := cat.findOp(key); ok {
			operations = append(operations, describeOperation(ref))
			if !seenInstrument[ref.Instrument.ID] {
				seenInstrument[ref.Instrument.ID] = true
				instruments = append(instruments, describeInstrument(*ref.Instrument))
			}
			continue
		}
		if inst, ok := cat.byID[key]; ok {
			instruments = append(instruments, describeInstrument(*inst))
			continue
		}
		missing = append(missing, key)
	}
	payload := map[string]any{
		"ok": true, "count": len(operations) + len(instruments),
		"operations": operations, "instruments": instruments,
		"reserved_args": reservedKeyDocs(),
	}
	if len(missing) > 0 {
		payload["not_found"] = missing
		payload["hint"] = "Unknown id. Use instr_search to find the right operation id."
	}
	return payload
}

// describeOperation 把一个操作展开成 agent 能据此构造调用的形态。
func describeOperation(ref opRef) map[string]any {
	op := ref.Op
	props := make(map[string]any, len(op.Parameters))
	required := make([]string, 0, len(op.Parameters))
	for name, spec := range op.Parameters {
		props[name] = paramSchema(spec)
		if spec.Required {
			required = append(required, name)
		}
	}
	schema := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		schema["required"] = required
	}
	out := map[string]any{
		"id": ref.Instrument.ID + "." + op.ID, "instrument": ref.Instrument.ID,
		"op": op.ID, "label": op.Label, "description": op.Description,
		"risk": op.Risk, "confirm": op.Confirm, "human_only": op.HumanOnly,
		"resources": op.Resources, "readback": op.Readback,
		"side_effects": op.SideEffects, "returns": op.Returns,
		"parameters": props, "parameter_schema": schema,
	}
	return out
}

// paramSchema 把 ParamSpec 翻译成 JSON Schema 片段（label/unit/range 都带上，
// 这样模型不需要再查文档就能填对值）。
func paramSchema(spec plugin.ParamSpec) map[string]any {
	out := map[string]any{"type": spec.Type}
	switch spec.Type {
	case "enum":
		options := make([]any, 0, len(spec.Options))
		for _, opt := range spec.Options {
			options = append(options, opt)
		}
		out["enum"] = options
	case "number":
		if spec.Min != nil {
			out["minimum"] = *spec.Min
		}
		if spec.Max != nil {
			out["maximum"] = *spec.Max
		}
		if spec.Step != nil {
			out["multipleOf"] = *spec.Step
		}
	}
	if spec.Label != "" {
		out["title"] = spec.Label
	}
	if spec.Unit != "" {
		out["unit"] = spec.Unit
	}
	if spec.Decimals > 0 {
		out["decimals"] = spec.Decimals
	}
	if spec.Default != nil {
		out["default"] = spec.Default
	}
	if spec.Help != "" {
		out["description"] = spec.Help
	}
	out["required"] = spec.Required
	return out
}

// describeInstrument 返回一台仪器的能力元数据（不含状态值）。
func describeInstrument(inst instrument) map[string]any {
	opIDs := make([]string, 0, len(inst.Operations))
	for _, op := range inst.Operations {
		opIDs = append(opIDs, op.ID)
	}
	return map[string]any{
		"id": inst.ID, "label": inst.Label, "badge": inst.Badge, "origin": inst.Origin,
		"provider": inst.ProviderLabel, "plugin": inst.Plugin,
		"online": inst.Online, "reachable": inst.Reachable, "hierarchy": inst.Hierarchy,
		"operations": opIDs, "fields": inst.Fields, "cards": inst.Cards,
		"settings": inst.Settings, "couplings": inst.Couplings, "poll": inst.Poll,
		"transports": inst.Transports, "knowledge": inst.Knowledge,
	}
}

// ---------------- instr_call ----------------

func (s *Server) toolCall(ctx context.Context, actor string, args map[string]any) map[string]any {
	opID := argString(args, "op")
	if opID == "" {
		return errorPayload("param_validation", "op is required", "pass op=\"<instrument>.<operation>\"")
	}
	rawArgs, err := argMap(args, "args")
	if err != nil {
		return errorPayload("param_validation", err.Error(), "args must be a JSON object")
	}
	cat := buildCatalog(s.hub.Instruments())
	ref, ok := cat.findOp(opID)
	if !ok {
		return errorPayload("unknown_operation", fmt.Sprintf("unknown operation %q", opID),
			"use instr_search to find the operation id; an empty query lists the whole catalog")
	}
	fullID := ref.Instrument.ID + "." + ref.Op.ID
	result, lease, errorPayload := s.executeOne(ctx, actor, ref, rawArgs)
	if result == nil {
		errorPayload["operation"] = fullID
		return errorPayload
	}
	payload := map[string]any{
		"ok": true, "instrument": result.Instrument, "operation": result.Operation,
		"result": result.Result, "changes": result.Changes,
		"seq": result.Seq, "latency_ms": result.LatencyMS, "request_id": result.RequestID,
		"source": result.Source,
	}
	// state_after 是"写后回读"的落地：agent 不必再发一次读命令。
	if len(result.StateAfter) > 0 {
		payload["state_after"] = result.StateAfter
	}
	if len(result.StateBefore) > 0 {
		payload["state_before"] = result.StateBefore
	}
	if lease != nil {
		payload["lease_used"] = map[string]any{
			"id": lease.ID, "resource": lease.Resource, "mode": lease.Mode,
			"owner": lease.Owner, "expires_at": lease.ExpiresAt,
		}
	}
	return payload
}

// executeOne 是 instr_call 与 batch 叶子共用的单操作执行体。
//
// 返回 (result, lease, errorPayload)：result 为 nil 时 errorPayload 是给调用方的
// 完整错误体（已带 hint），lease 是本次为调用取得/沿用的租约（可能为 nil）。
func (s *Server) executeOne(ctx context.Context, actor string, ref opRef, rawArgs map[string]any) (*model.OperationResult, *model.Lease, map[string]any) {
	deviceArgs, reserved := extractReserved(rawArgs)
	if err := validateDeviceArgs(ref.Op, deviceArgs); err != nil {
		return nil, nil, errorPayload("param_validation", err.Error(),
			"call instr_describe on "+ref.Instrument.ID+"."+ref.Op.ID+" to see the parameter schema")
	}

	var lease *model.Lease
	if spec, ok := reserved["lease"]; ok && spec != nil {
		req, err := leaseRequestFrom(spec, ref, actor)
		if err != nil {
			return nil, nil, errorPayload("param_validation", "invalid args.lease: "+err.Error(),
				"args.lease = {\"resource\":\"instrument\",\"mode\":\"exclusive\",\"ttl_seconds\":60}")
		}
		acquired, err := s.hub.Acquire(ctx, req)
		if err != nil {
			payload := errorPayload(classifyLeaseError(err), err.Error(), leaseHint(err, ref, actor))
			return nil, nil, payload
		}
		lease = &acquired
	}

	leaseID := argString(reserved, "lease_id")
	fencing := argString(reserved, "fencing_token")
	if lease != nil {
		leaseID = lease.ID
		fencing = lease.FencingToken
	}
	requestID := argString(reserved, "request_id")
	if requestID == "" && ref.Op.Risk != "read_only" {
		// 写操作必须有 request_id（hub 的幂等键）；为每次调用生成一个，
		// 同一 request_id 重放会命中幂等缓存而不是再发一次 SCPI。
		requestID = newRequestID()
	}
	source := argString(reserved, "source")
	if source == "" {
		source = "agent"
	}

	releaseAfter := argBool(reserved, "release_after")
	executed, err := s.hub.Execute(ctx, hub.ExecuteRequest{
		Actor: actor, Operation: ref.Instrument.ID + "." + ref.Op.ID, Arguments: deviceArgs,
		RequestID: requestID, LeaseID: leaseID, FencingToken: fencing,
		Confirm: argBool(reserved, "confirm"), Source: source,
	})
	if err != nil {
		payload := errorPayload(classifyHubError(err), err.Error(), callHint(err, ref, actor))
		if lease != nil {
			payload["lease_used"] = map[string]any{"id": lease.ID, "resource": lease.Resource}
			if releaseAfter {
				_ = s.hub.Release(context.Background(), actor, lease.ID, "instr_call release_after (failed call)")
			}
		}
		return nil, lease, payload
	}
	if lease != nil && releaseAfter {
		if err := s.hub.Release(context.Background(), actor, lease.ID, "instr_call release_after"); err != nil {
			// 释放失败不影响操作结果，但要如实告知（租约仍被自己持有）。
			executed.Result = withNote(executed.Result, "release_failed: "+err.Error())
		}
	}
	// 流操作（波形/截图）默认压成摘要：base64/浮点数组原样回传会瞬间吃光上下文。
	if isStreamOp(ref.Op.ID) && !argBool(reserved, "full_result") {
		executed.Result = compactStreamResult(executed.Result)
	}
	return &executed, lease, nil
}

// leaseRequestFrom 解析 args.lease。
func leaseRequestFrom(spec any, ref opRef, actor string) (hub.LeaseRequest, error) {
	m, ok := spec.(map[string]any)
	if !ok {
		return hub.LeaseRequest{}, fmt.Errorf("must be an object")
	}
	req := hub.LeaseRequest{Actor: actor, Instrument: ref.Instrument.ID, Resource: "instrument", Mode: model.LeaseExclusive}
	if v := argString(m, "instrument"); v != "" {
		req.Instrument = v
	}
	if v := argString(m, "resource"); v != "" {
		req.Resource = v
	}
	if v := argString(m, "mode"); v != "" {
		req.Mode = model.LeaseMode(v)
	}
	req.Purpose = argString(m, "purpose")
	req.TTLSeconds = argInt(m, "ttl_seconds", 60)
	req.Force = argBool(m, "force")
	if req.Instrument != ref.Instrument.ID {
		return hub.LeaseRequest{}, fmt.Errorf("instrument %q does not match the operation's instrument %q", req.Instrument, ref.Instrument.ID)
	}
	if req.Mode != model.LeaseObserve && req.Mode != model.LeaseShared && req.Mode != model.LeaseExclusive {
		return hub.LeaseRequest{}, fmt.Errorf("mode must be observe/shared/exclusive")
	}
	if req.TTLSeconds < 1 || req.TTLSeconds > 3600 {
		return hub.LeaseRequest{}, fmt.Errorf("ttl_seconds must be within 1-3600")
	}
	return req, nil
}

// validateDeviceArgs 在**下发设备之前**按 ParamSpec 校验（枚举错值会变成真实 SCPI）。
func validateDeviceArgs(op plugin.Operation, args map[string]any) error {
	for key := range args {
		if _, ok := op.Parameters[key]; !ok {
			return fmt.Errorf("unknown argument %q", key)
		}
	}
	for key, spec := range op.Parameters {
		value, ok := args[key]
		if !ok {
			if spec.Required {
				return fmt.Errorf("missing argument %q", key)
			}
			continue
		}
		switch spec.Type {
		case "number":
			num, ok := toFloat(value)
			if !ok {
				return fmt.Errorf("%s must be a number", key)
			}
			if spec.Min != nil && num < *spec.Min {
				return fmt.Errorf("%s=%v below minimum %v", key, num, *spec.Min)
			}
			if spec.Max != nil && num > *spec.Max {
				return fmt.Errorf("%s=%v above maximum %v", key, num, *spec.Max)
			}
		case "boolean":
			if _, ok := value.(bool); !ok {
				return fmt.Errorf("%s must be a boolean", key)
			}
		case "string":
			if _, ok := value.(string); !ok {
				return fmt.Errorf("%s must be a string", key)
			}
		case "enum":
			text, ok := value.(string)
			if !ok {
				return fmt.Errorf("%s must be a string", key)
			}
			matched := false
			for _, opt := range spec.Options {
				if strings.EqualFold(opt, text) {
					matched = true
					break
				}
			}
			if !matched {
				return fmt.Errorf("%s=%q not in %v", key, text, spec.Options)
			}
		}
	}
	return nil
}

func toFloat(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case json.Number:
		f, err := v.Float64()
		return f, err == nil
	}
	return 0, false
}

// ---------------- 错误分类与 hint ----------------

// classifyHubError 把 hub.Execute 的错误文本映射成稳定的 error_type。
//
// 为什么按文本分类：hub 的错误是 fmt.Errorf 生成的（没有错误码类型），而改 hub
// 不归本包负责。判据都取错误文本里的固定前缀，这些串在 hub_test 里被断言过。
func classifyHubError(err error) string {
	msg := err.Error()
	switch {
	case strings.HasPrefix(msg, "lease_required"):
		return "lease_required"
	case strings.HasPrefix(msg, "fencing_failed"):
		return "fencing_failed"
	case msg == "exclusive_lease_required_for_write":
		return "exclusive_lease_required"
	case strings.HasPrefix(msg, "lease_resource_mismatch"):
		return "lease_resource_mismatch"
	case msg == "confirm_required":
		return "confirm_required"
	case strings.HasPrefix(msg, "human_only"):
		return "human_only"
	case strings.HasPrefix(msg, "request_id conflict"):
		return "request_id_conflict"
	case msg == "request_outcome_unknown":
		return "request_outcome_unknown"
	case msg == "request is already in progress":
		return "request_in_progress"
	case msg == "unknown instrument":
		return "unknown_instrument"
	case strings.HasPrefix(msg, "unknown operation"):
		return "unknown_operation"
	case strings.Contains(msg, "missing argument"), strings.Contains(msg, "unknown argument"),
		strings.Contains(msg, "must be a "), strings.Contains(msg, "below minimum"),
		strings.Contains(msg, "above maximum"), strings.Contains(msg, "not in ["):
		return "param_validation"
	case strings.HasPrefix(msg, "operation failed:"):
		return "operation_failed"
	}
	return "device_error"
}

// callHint 给出"下一步具体做什么"——租约/确认这类拒绝没有 hint 时 agent 只会重试。
func callHint(err error, ref opRef, actor string) string {
	msg := err.Error()
	opID := ref.Instrument.ID + "." + ref.Op.ID
	switch {
	case strings.HasPrefix(msg, "lease_required"):
		return "No lease presented. Acquire one in the same call: args.lease={\"resource\":\"instrument\",\"ttl_seconds\":60} " +
			"(actor " + actor + " owns it), or POST /v1/leases with resource " + resourcesText(ref.Op) +
			" and pass lease_id + fencing_token."
	case msg == "exclusive_lease_required_for_write":
		return "Writes need mode=exclusive. Re-acquire with args.lease={\"resource\":\"instrument\",\"mode\":\"exclusive\"}."
	case strings.HasPrefix(msg, "fencing_failed"):
		return "The lease was superseded, released or expired (or the token does not match). " +
			"Acquire a fresh lease and retry with its new id + fencing_token; do not reuse the old token."
	case strings.HasPrefix(msg, "lease_resource_mismatch"):
		return "The lease covers " + resourcesText(ref.Op) + "; acquire a lease on a matching resource " +
			"(or resource=instrument) and retry."
	case msg == "confirm_required":
		return "This operation declares confirm. Verify intent (it changes real hardware state), then repeat " +
			"the same call with args.confirm=true."
	case strings.HasPrefix(msg, "human_only"):
		return "human_only operations are refused for agents even with confirm=true. Ask a human to run " +
			opID + " in the hub UI (source=human)."
	case strings.HasPrefix(msg, "request_id conflict"):
		return "This request_id was used before with different arguments. Use a new request_id (or omit it to " +
			"let instr_call generate one)."
	case msg == "request_outcome_unknown":
		return "A previous call with this request_id failed with unknown outcome. Re-read the instrument state " +
			"first, then retry with a NEW request_id."
	case msg == "request is already in progress":
		return "A call with this request_id is still running. Wait for it instead of retrying."
	case classifyHubError(err) == "param_validation":
		return "Fix the arguments (see instr_describe) — nothing was sent to the device."
	case strings.HasPrefix(msg, "operation failed:"):
		return "The device rejected or failed the operation; state fields are now marked stale. Re-read state " +
			"(instr_call on a status/measure operation) before deciding the next step."
	}
	return ""
}

// leaseHint 是租约获取失败的处置建议。
func leaseHint(err error, ref opRef, actor string) string {
	msg := err.Error()
	switch {
	case strings.HasPrefix(msg, "resource_busy"):
		return "Another actor holds the conflicting lease. Wait for it to expire, use a different resource, or " +
			"ask the holder to release it; only pass force=true if you are sure you may preempt."
	case msg == "unknown instrument":
		return "Check the instrument id with instr_devices."
	}
	return "Lease not acquired; nothing was sent to the device."
}

func classifyLeaseError(err error) string {
	if strings.HasPrefix(err.Error(), "resource_busy") {
		return "resource_busy"
	}
	return "lease_failed"
}

func resourcesText(op plugin.Operation) string {
	if len(op.Resources) == 0 {
		return "instrument"
	}
	return strings.Join(op.Resources, ", ")
}

func withNote(result map[string]any, note string) map[string]any {
	if result == nil {
		return map[string]any{"note": note}
	}
	out := make(map[string]any, len(result)+1)
	for k, v := range result {
		out[k] = v
	}
	out["note"] = note
	return out
}

// ---------------- 结果压缩 ----------------

// isStreamOp 与 hub 的 isStreamOperation 判据一致（waveform / screenshot*）。
// 这里重复一份是为了"是否压缩"这个**展示层**决策，不改变 hub 的执行路径。
func isStreamOp(opID string) bool {
	local := strings.ToLower(strings.TrimSpace(opID))
	if i := strings.LastIndex(local, "."); i >= 0 {
		local = local[i+1:]
	}
	return local == "waveform" || strings.HasPrefix(local, "screenshot")
}

// compactStreamResult 把波形/截图结果压成摘要，保留量级信息（min/max/点数）。
func compactStreamResult(result map[string]any) map[string]any {
	if result == nil {
		return nil
	}
	out := make(map[string]any, len(result)+2)
	compacted := false
	for key, value := range result {
		switch v := value.(type) {
		case []float64:
			if len(v) > 64 {
				out[key] = summarizeFloats(v)
				compacted = true
				continue
			}
		case []any:
			if len(v) > 64 {
				out[key] = map[string]any{"count": len(v), "summary": "array omitted (too large)"}
				compacted = true
				continue
			}
		case string:
			if len(v) > 4096 {
				out[key] = map[string]any{"chars": len(v), "summary": "string omitted (too large; set args.full_result=true to get it)"}
				compacted = true
				continue
			}
		}
		out[key] = value
	}
	if compacted {
		out["result_compacted"] = true
		out["note"] = "Stream result compacted. Pass args.full_result=true to receive the full payload " +
			"(large: waveform arrays / base64 image)."
	}
	return out
}

func summarizeFloats(v []float64) map[string]any {
	minV, maxV := v[0], v[0]
	for _, x := range v {
		if x < minV {
			minV = x
		}
		if x > maxV {
			maxV = x
		}
	}
	return map[string]any{
		"count": len(v), "min": minV, "max": maxV,
		"first": v[0], "last": v[len(v)-1],
		"summary": "samples omitted (set args.full_result=true for the full array)",
	}
}

// ---------------- 小工具 ----------------

func newRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "mcp-" + hex.EncodeToString(b[:8])
	}
	return "mcp-" + hex.EncodeToString(b[:])
}

func argBool(m map[string]any, key string) bool {
	v, ok := m[key].(bool)
	return ok && v
}

func argString(m map[string]any, key string) string {
	v, ok := m[key].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(v)
}

func argInt(m map[string]any, key string, fallback int) int {
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n)
		}
	}
	return fallback
}

func argMap(m map[string]any, key string) (map[string]any, error) {
	raw, ok := m[key]
	if !ok || raw == nil {
		return map[string]any{}, nil
	}
	switch v := raw.(type) {
	case map[string]any:
		return v, nil
	case string:
		// 有些客户端把 object 参数以 JSON 字符串发来（旧版 harness 的已知行为）。
		var out map[string]any
		if err := json.Unmarshal([]byte(v), &out); err != nil {
			return nil, fmt.Errorf("%s must be a JSON object", key)
		}
		return out, nil
	}
	return nil, fmt.Errorf("%s must be a JSON object", key)
}

// argStringList 接受 "a,b,c" 或 ["a","b","c"]（两种客户端写法都出现过）。
func argStringList(m map[string]any, key string) []string {
	switch v := m[key].(type) {
	case string:
		var out []string
		for _, part := range strings.Split(v, ",") {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	}
	return nil
}

// oneLine 把多行描述压成一行（search 结果要紧凑）。
func oneLine(text string) string {
	text = strings.TrimSpace(text)
	text = strings.Join(strings.Fields(text), " ")
	const limit = 160
	if len(text) > limit {
		return text[:limit] + "..."
	}
	return text
}
