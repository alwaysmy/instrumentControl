package mcp

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// 本文件是 Batch Plan DSL v1 的**结构 + 静态作用域**校验（纯函数，零 I/O）。
//
// 契约来源：docs/gpt_qa/2026-09-23-instrument-gateway-arch.md 的 Q3/Q4，以及
// mcp_instruments/plan.py。Go 侧刻意逐条对齐（同样的键名、同样的错误码、同样的
// 验证次序），这样为 Python 服务写的 plan 在 hub 上语义不变。
//
// 三条裁定（改之前先读）：
//
//  1. 变量引用是**类型化节点** `{"$var":"name"}`，必须占据完整 JSON 值；
//     不支持字符串模板（"$freq" 会变成真实 SCPI 参数的一部分，得不偿失）。
//  2. **严格词法作用域**：foreach 变量只在 body 内可见；capture 只对其后的同级
//     sibling 可见；foreach 内 capture **不能逃逸**到外层。全部在 preflight 静态拒绝。
//  3. 规模上限**精确计数但不展开**：嵌套 foreach 用乘法计数，内存与 AST 相关、
//     与展开后的叶子数无关。超限时**一次仪器调用都不发生**。

// PLAN_VERSION 是 DSL 版本。
const PLAN_VERSION = 1

const (
	// serverMaxLeafSteps 是服务器硬上限（plan 里的 max_leaf_steps 只能更严）。
	serverMaxLeafSteps = 500
	// serverMaxNestingDepth 是嵌套深度硬上限（只数 foreach 层数）。
	serverMaxNestingDepth = 4
	// maxCaptureSteps 是"一个 plan 里最多几个 capture"，防止 capture_log 撑爆响应。
	maxCaptureSteps = 200
)

var (
	varKey       = "$var"
	identRe      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	pointerRe    = regexp.MustCompile(`^(?:/(?:[^~/]|~[01])*)+$`)
	onErrorModes = []string{"stop", "continue"}
)

// planIssue 是一条 preflight 问题。path 是 JSON Pointer，便于模型自纠。
type planIssue struct {
	Path    string `json:"path"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// validatedPlan 是通过 preflight 的 plan（仍是原始结构，执行期才解析变量）。
type validatedPlan struct {
	Steps             []any
	OnError           string
	MaxLeafSteps      int
	MaxNestingDepth   int
	ExecutionDeadline float64 // 秒；0 表示无 deadline
	LeafCount         int
	Depth             int
}

func isVarRef(node any) bool {
	m, ok := node.(map[string]any)
	if !ok || len(m) != 1 {
		return false
	}
	raw, ok := m[varKey]
	if !ok {
		return false
	}
	name, ok := raw.(string)
	return ok && identRe.MatchString(name)
}

// resolvePointer 按 RFC 6901 取值，**绝不猜字段**：取不到就是取不到。
func resolvePointer(doc any, pointer string) (any, bool) {
	if pointer == "" {
		return doc, true
	}
	if !pointerRe.MatchString(pointer) {
		return nil, false
	}
	cur := doc
	for _, raw := range strings.Split(pointer, "/")[1:] {
		token := strings.ReplaceAll(strings.ReplaceAll(raw, "~1", "/"), "~0", "~")
		switch node := cur.(type) {
		case map[string]any:
			next, ok := node[token]
			if !ok {
				return nil, false
			}
			cur = next
		case []any:
			idx := 0
			if token == "" {
				return nil, false
			}
			for _, ch := range token {
				if ch < '0' || ch > '9' {
					return nil, false
				}
				idx = idx*10 + int(ch-'0')
			}
			if idx >= len(node) {
				return nil, false
			}
			cur = node[idx]
		default:
			return nil, false
		}
	}
	return cur, true
}

// validatePlan 按固定次序做 preflight（次序见文件头；不要互换）。
//
// opExists 用于查操作是否存在；nil 时跳过该步（便于离线单测）。
func validatePlan(raw any, opExists func(string) bool) (*validatedPlan, []planIssue) {
	var issues []planIssue
	add := func(path, code, message string) {
		if path == "" {
			path = "/"
		}
		issues = append(issues, planIssue{Path: path, Code: code, Message: message})
	}

	// ② 结构
	root, ok := raw.(map[string]any)
	if !ok {
		add("/", "bad_plan", "plan must be a JSON object")
		return nil, issues
	}
	allowed := map[string]bool{
		"plan_version": true, "steps": true, "on_error": true, "execution_deadline_s": true,
		"max_leaf_steps": true, "max_nesting_depth": true,
	}
	for key := range root {
		if !allowed[key] {
			add("/", "unknown_key", fmt.Sprintf("plan has unknown key %q", key))
		}
	}
	for _, key := range []string{"plan_version", "steps", "on_error", "max_leaf_steps", "max_nesting_depth"} {
		if _, ok := root[key]; !ok {
			add("/", "missing_key", fmt.Sprintf("missing required key %q", key))
		}
	}

	// ③ plan_version
	if pv := root["plan_version"]; pv != float64(PLAN_VERSION) && pv != PLAN_VERSION {
		add("/plan_version", "bad_plan_version", fmt.Sprintf("plan_version must be %d, got %v", PLAN_VERSION, pv))
	}
	onError, _ := root["on_error"].(string)
	if !contains(onErrorModes, onError) {
		add("/on_error", "bad_on_error", fmt.Sprintf("on_error must be one of %v, got %v", onErrorModes, root["on_error"]))
	}
	mls, ok := root["max_leaf_steps"].(float64)
	if !ok || mls < 1 || mls != float64(int(mls)) {
		add("/max_leaf_steps", "bad_max_leaf_steps", "max_leaf_steps must be an integer >= 1")
	}
	mnd, ok := root["max_nesting_depth"].(float64)
	if !ok || mnd < 0 || mnd != float64(int(mnd)) {
		add("/max_nesting_depth", "bad_max_nesting_depth", "max_nesting_depth must be an integer >= 0")
	}
	deadline := 0.0
	if rawDeadline, present := root["execution_deadline_s"]; present && rawDeadline != nil {
		d, ok := rawDeadline.(float64)
		if !ok || d <= 0 {
			add("/execution_deadline_s", "bad_deadline", "execution_deadline_s must be a number > 0")
		} else {
			deadline = d
		}
	}
	if len(issues) > 0 {
		return nil, issues
	}

	steps, ok := root["steps"].([]any)
	if !ok || len(steps) == 0 {
		add("/steps", "bad_steps", "steps must be a non-empty array")
		return nil, issues
	}
	maxDepth := int(mnd)
	checkSteps(steps, "", 0, maxDepth, &issues)
	if len(issues) > 0 {
		return nil, issues
	}

	// ④ 操作存在性
	if opExists != nil {
		for _, leaf := range iterLeafOps(steps, "") {
			if !opExists(leaf.op) {
				add(leaf.path+"/op", "unknown_operation",
					fmt.Sprintf("unregistered operation %q; use instr_search to find it", leaf.op))
			}
		}
		if len(issues) > 0 {
			return nil, issues
		}
	}

	// ⑤ 词法作用域（含 capture 数量上限）
	walkScope(steps, nil, "", &issues)
	if len(issues) > 0 {
		return nil, issues
	}

	// ⑥⑦⑧ 深度 / 精确计数 / 服务器硬上限
	depth := measureDepth(steps, 0)
	effective := int(mls)
	if effective > serverMaxLeafSteps {
		effective = serverMaxLeafSteps
	}
	count := countLeaves(steps, effective)
	if count > effective {
		add("/max_leaf_steps", "too_many_leaf_steps",
			fmt.Sprintf("expanded leaf count exceeds %d (plan declares %d, server hard limit %d)",
				effective, int(mls), serverMaxLeafSteps))
	}
	if depth > serverMaxNestingDepth {
		add("/", "too_deep_server_limit",
			fmt.Sprintf("nesting depth %d exceeds the server hard limit %d", depth, serverMaxNestingDepth))
	}
	if len(issues) > 0 {
		return nil, issues
	}
	return &validatedPlan{
		Steps: steps, OnError: onError, MaxLeafSteps: int(mls), MaxNestingDepth: maxDepth,
		ExecutionDeadline: deadline, LeafCount: count, Depth: depth,
	}, nil
}

// checkSteps 递归做结构校验（含每层嵌套深度）。
func checkSteps(steps []any, path string, depth, maxDepth int, issues *[]planIssue) {
	add := func(p, code, message string) {
		if p == "" {
			p = "/"
		}
		*issues = append(*issues, planIssue{Path: p, Code: code, Message: message})
	}
	if depth > maxDepth {
		add(path, "too_deep", fmt.Sprintf("nesting depth %d exceeds max_nesting_depth=%d", depth, maxDepth))
		return
	}
	for i, rawStep := range steps {
		sp := fmt.Sprintf("%s/%d", path, i)
		step, ok := rawStep.(map[string]any)
		if !ok {
			add(sp, "bad_step", "step must be an object")
			continue
		}
		_, hasForeach := step["foreach"]
		op, hasOp := step["op"]
		switch {
		case hasForeach:
			for key := range step {
				if key != "foreach" && key != "steps" {
					add(sp, "bad_step", fmt.Sprintf("foreach step has unknown key %q", key))
				}
			}
			spec, ok := step["foreach"].(map[string]any)
			if !ok {
				add(sp+"/foreach", "bad_foreach", "foreach must be an object")
			} else {
				for key := range spec {
					if key != "var" && key != "values" {
						add(sp+"/foreach", "bad_foreach", fmt.Sprintf("foreach has unknown key %q", key))
					}
				}
				if v, ok := spec["var"].(string); !ok || !identRe.MatchString(v) {
					add(sp+"/foreach/var", "bad_identifier", fmt.Sprintf("foreach.var is not a valid identifier: %v", spec["var"]))
				}
				values, ok := spec["values"].([]any)
				if !ok || len(values) == 0 {
					add(sp+"/foreach/values", "bad_foreach_values", "foreach.values must be a non-empty array")
				} else {
					checkLiteral(values, sp+"/foreach/values", issues)
				}
			}
			body, ok := step["steps"].([]any)
			if !ok {
				add(sp+"/steps", "bad_steps", "foreach body (steps) must be a non-empty array")
				continue
			}
			checkSteps(body, sp+"/steps", depth+1, maxDepth, issues)
		case hasOp:
			for key := range step {
				if key != "op" && key != "args" && key != "capture" {
					add(sp, "bad_step", fmt.Sprintf("operation step has unknown key %q", key))
				}
			}
			id, ok := op.(string)
			if !ok || !strings.Contains(id, ".") || strings.HasPrefix(id, ".") || strings.HasSuffix(id, ".") {
				add(sp+"/op", "bad_op_id", fmt.Sprintf("op must be \"<instrument>.<operation>\", got %v", op))
			}
			if args, present := step["args"]; present {
				checkArgs(args, sp+"/args", issues)
			}
			if cap, present := step["capture"]; present {
				checkCapture(cap, sp+"/capture", issues)
			}
		default:
			add(sp, "bad_step", "step must be an operation (with \"op\") or a foreach")
		}
	}
}

// checkLiteral：标量/数组/对象，对象里不许出现 $var（会与引用混淆）。
func checkLiteral(node any, path string, issues *[]planIssue) {
	switch v := node.(type) {
	case nil, bool, string, float64:
		return
	case []any:
		for i, item := range v {
			checkLiteral(item, fmt.Sprintf("%s/%d", path, i), issues)
		}
		return
	case map[string]any:
		if _, bad := v[varKey]; bad {
			*issues = append(*issues, planIssue{Path: path, Code: "var_in_literal",
				Message: fmt.Sprintf("literal objects must not contain %q", varKey)})
			return
		}
		for k, item := range v {
			checkLiteral(item, path+"/"+k, issues)
		}
		return
	}
	*issues = append(*issues, planIssue{Path: path, Code: "bad_literal",
		Message: fmt.Sprintf("not a literal value: %T", node)})
}

func checkArgs(args any, path string, issues *[]planIssue) {
	m, ok := args.(map[string]any)
	if !ok {
		*issues = append(*issues, planIssue{Path: path, Code: "bad_args", Message: "args must be an object"})
		return
	}
	if _, bad := m[varKey]; bad {
		*issues = append(*issues, planIssue{Path: path, Code: "var_in_args",
			Message: fmt.Sprintf("args itself cannot be a %q reference", varKey)})
	}
	for key, value := range m {
		checkRuntimeValue(value, path+"/"+key, issues)
	}
}

// checkRuntimeValue：字面量，或一个**完整的** {"$var": ...} 节点。
func checkRuntimeValue(node any, path string, issues *[]planIssue) {
	if m, ok := node.(map[string]any); ok {
		if _, isRef := m[varKey]; isRef {
			if !isVarRef(node) {
				*issues = append(*issues, planIssue{Path: path, Code: "bad_var_ref",
					Message: fmt.Sprintf("a %q reference must be {\"$var\":\"<identifier>\"} and nothing else", varKey)})
			}
			return
		}
	}
	checkLiteral(node, path, issues)
}

func checkCapture(cap any, path string, issues *[]planIssue) {
	m, ok := cap.(map[string]any)
	if !ok {
		*issues = append(*issues, planIssue{Path: path, Code: "bad_capture", Message: "capture must be an object"})
		return
	}
	for key := range m {
		if key != "var" && key != "source" && key != "pointer" {
			*issues = append(*issues, planIssue{Path: path, Code: "bad_capture",
				Message: fmt.Sprintf("capture has unknown key %q", key)})
		}
	}
	if v, ok := m["var"].(string); !ok || !identRe.MatchString(v) {
		*issues = append(*issues, planIssue{Path: path + "/var", Code: "bad_identifier",
			Message: fmt.Sprintf("capture.var is not a valid identifier: %v", m["var"])})
	}
	if source, _ := m["source"].(string); source != "result" {
		*issues = append(*issues, planIssue{Path: path + "/source", Code: "bad_capture_source",
			Message: "capture.source only supports \"result\""})
	}
	if rawPointer, present := m["pointer"]; present {
		p, ok := rawPointer.(string)
		if !ok || !pointerRe.MatchString(p) {
			*issues = append(*issues, planIssue{Path: path + "/pointer", Code: "bad_pointer",
				Message: fmt.Sprintf("capture.pointer is not a valid RFC 6901 JSON Pointer: %v", rawPointer)})
		}
	}
}

// countLeaves 精确计数但不展开；一旦超限立即返回 limit+1。
func countLeaves(steps []any, limit int) int {
	total := 0
	for _, rawStep := range steps {
		step, ok := rawStep.(map[string]any)
		if !ok {
			continue
		}
		if _, hasOp := step["op"]; hasOp {
			total++
		} else if spec, hasForeach := step["foreach"].(map[string]any); hasForeach {
			values, _ := spec["values"].([]any)
			body, _ := step["steps"].([]any)
			product := len(values) * countLeaves(body, limit)
			if product > limit || total+product > limit {
				return limit + 1
			}
			total += product
		}
		if total > limit {
			return limit + 1
		}
	}
	return total
}

func measureDepth(steps []any, depth int) int {
	best := depth
	for _, rawStep := range steps {
		step, ok := rawStep.(map[string]any)
		if !ok {
			continue
		}
		if _, hasForeach := step["foreach"]; hasForeach {
			body, _ := step["steps"].([]any)
			if d := measureDepth(body, depth+1); d > best {
				best = d
			}
		}
	}
	return best
}

// leafOp 是 iterLeafOps 的一条（foreach 不展开，body 只走一次）。
type leafOp struct {
	path string
	op   string
	step map[string]any
}

func iterLeafOps(steps []any, basePath string) []leafOp {
	var out []leafOp
	for i, rawStep := range steps {
		step, ok := rawStep.(map[string]any)
		if !ok {
			continue
		}
		p := fmt.Sprintf("%s/steps/%d", basePath, i)
		if op, hasOp := step["op"].(string); hasOp {
			out = append(out, leafOp{path: p, op: op, step: step})
			continue
		}
		if _, hasForeach := step["foreach"]; hasForeach {
			body, _ := step["steps"].([]any)
			out = append(out, iterLeafOps(body, p)...)
		}
	}
	return out
}

// walkScope 静态检查变量可见性、禁止 shadowing、限制 capture 数量。
//
// 每个 lexical block（root 或某个 foreach body）有自己的 local 集合；capture 写入
// 当前 block 的 local —— 于是 foreach 内的 capture 随 block 结束自然消失，
// 逃逸是**结构性不可能**，而不是靠检查拦住。
func walkScope(steps []any, scope []map[string]bool, path string, issues *[]planIssue) {
	local := map[string]bool{}
	captures := 0
	visible := func() map[string]bool {
		out := map[string]bool{}
		for _, s := range scope {
			for name := range s {
				out[name] = true
			}
		}
		for name := range local {
			out[name] = true
		}
		return out
	}
	add := func(p, code, message string) {
		if p == "" {
			p = "/"
		}
		*issues = append(*issues, planIssue{Path: p, Code: code, Message: message})
	}
	for i, rawStep := range steps {
		step, ok := rawStep.(map[string]any)
		if !ok {
			continue
		}
		sp := fmt.Sprintf("%s/steps/%d", path, i)
		if _, hasOp := step["op"]; hasOp {
			for _, ref := range collectVarRefs(step["args"], sp+"/args") {
				if !visible()[ref.name] {
					add(ref.path, "undefined_variable",
						fmt.Sprintf("variable %q is not visible here (strict lexical scope; a capture inside a foreach cannot escape)", ref.name))
				}
			}
			if cap, ok := step["capture"].(map[string]any); ok {
				name, _ := cap["var"].(string)
				if name != "" {
					captures++
					if local[name] {
						add(sp+"/capture/var", "duplicate_variable",
							fmt.Sprintf("variable %q declared twice in the same scope (shadowing is not allowed)", name))
					} else if visible()[name] {
						add(sp+"/capture/var", "duplicate_variable",
							fmt.Sprintf("capture variable %q shadows an outer variable (shadowing is not allowed)", name))
					} else {
						local[name] = true
					}
				}
			}
			continue
		}
		if spec, hasForeach := step["foreach"].(map[string]any); hasForeach {
			varName, _ := spec["var"].(string)
			if varName != "" {
				if local[varName] {
					add(sp+"/foreach/var", "duplicate_variable",
						fmt.Sprintf("variable %q declared twice in the same scope (shadowing is not allowed)", varName))
				} else if visible()[varName] {
					add(sp+"/foreach/var", "duplicate_variable",
						fmt.Sprintf("foreach variable %q shadows an outer variable (shadowing is not allowed)", varName))
				}
			}
			inner := append(append([]map[string]bool{}, scope...), local)
			if varName != "" {
				inner = append(inner, map[string]bool{varName: true})
			}
			body, _ := step["steps"].([]any)
			walkScope(body, inner, sp, issues)
		}
	}
	if captures > maxCaptureSteps {
		add(path, "too_many_captures",
			fmt.Sprintf("at most %d capture steps per plan, got %d", maxCaptureSteps, captures))
	}
}

type varRef struct{ path, name string }

func collectVarRefs(node any, path string) []varRef {
	if isVarRef(node) {
		name, _ := node.(map[string]any)[varKey].(string)
		return []varRef{{path: path, name: name}}
	}
	var out []varRef
	switch v := node.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			out = append(out, collectVarRefs(v[k], path+"/"+k)...)
		}
	case []any:
		for i, item := range v {
			out = append(out, collectVarRefs(item, fmt.Sprintf("%s/%d", path, i))...)
		}
	}
	return out
}

// formatIssues 把问题列表压成一行（放进 error 字段，issues 另给结构化数组）。
func formatIssues(issues []planIssue) string {
	parts := make([]string, 0, len(issues))
	for _, issue := range issues {
		parts = append(parts, fmt.Sprintf("%s: [%s] %s", issue.Path, issue.Code, issue.Message))
	}
	return strings.Join(parts, "; ")
}

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}
