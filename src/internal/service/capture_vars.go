package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"

	"gopkg.in/yaml.v3"

	"github.com/alexazhou/llm_mock_server/internal/model"
	"github.com/alexazhou/llm_mock_server/internal/utils"
)

// 本文件实现 round 级捕获变量（input.capture）：加载期把正则与「括号 → 变量名」
// 映射编译好，运行期从请求里取值写进 model.RequestContext.Vars，供 output 里的
// {var: …} 引用。
//
// 两类值来源决定变量类型：
//   - 写了 regex：变量是 string（正则捕获）；
//   - 省略 regex：直接取系统 key 的原始值，类型原样保留（可能是数字/布尔/对象/数组）。
//
// 写了 `as: int` 时，上述取到的值再转成整数（JSON number，内部用 utils.Number 保原文），
// 供 integer 类型的工具参数使用；转换失败（不是十进制整数）明确报错，不回退字符串。

// varNamePattern 是捕获变量名的合法形态；与 YAML key 的书写习惯一致。
var varNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// 变量名不允许点号，因此天然不可能与系统 key（request.* / script.* / round.*）
// 重名：「与系统 key 前缀冲突」这条规则由命名形态自动满足，无需单独判断。

// CaptureTarget 是一条「捕获组序号 → 变量名」映射。直取形态（Regex == nil）Group 为 -1。
type CaptureTarget struct {
	Name  string
	Group int
}

// CompiledCapture 是一条编译完成的捕获声明。
type CompiledCapture struct {
	// Source 是数据来源（系统 key + field/mode/path）。
	Source *SystemKey
	// Regex 为空表示直取 Source 的原始值。
	Regex *regexp.Regexp
	// Targets 是变量映射：正则形态每项带组号，直取形态恰好一项且 Group = -1。
	Targets []CaptureTarget
	// AsInt 为 true 表示 `as: int`：取到的值要转成整数（JSON number）。
	AsInt bool
}

// CaptureValueError 表示「值取到了，但按 as 指定的类型转换失败」。
// 调用方据此给出比「capture evaluation failed」更明确的报错（点名变量、原值与 as）。
type CaptureValueError struct {
	Variable string
	// Raw 是原值的可读文本（字符串取原文，其他类型是 JSON 记号）。
	Raw string
	// As 是 as 的取值（目前只有 int）。
	As string
	// Reason 说明为什么转不成（不是十进制整数 / 超出 64 位范围 / 类型不支持）。
	Reason string
}

func (e *CaptureValueError) Error() string {
	return fmt.Sprintf("capture variable %q: %s (as: %s)", e.Variable, e.Reason, e.As)
}

// captureCompileError 是一条捕获声明的编译错误，Index 用于把错误定位回 YAML 序列项。
type captureCompileError struct {
	Index   int
	Message string
}

func (e *captureCompileError) Error() string { return e.Message }

// CompileCaptures 编译并校验一个 round 的捕获声明。
// basePath 形如 rounds[1].input.capture，用于错误信息里的路径。
func CompileCaptures(roundIndex int, basePath string, list []model.Capture) ([]*CompiledCapture, error) {
	if len(list) == 0 {
		return nil, nil
	}
	compiled := make([]*CompiledCapture, 0, len(list))
	seen := make(map[string]int, len(list))
	for i := range list {
		item := &list[i]
		cap, names, err := compileCapture(basePath, i, item)
		if err != nil {
			return nil, &captureCompileError{Index: i, Message: err.Error()}
		}
		for _, name := range names {
			if prev, ok := seen[name]; ok {
				return nil, &captureCompileError{Index: i,
					Message: fmt.Sprintf("duplicate capture variable %q; it is already declared by %s[%d]", name, basePath, prev)}
			}
			seen[name] = i
		}
		compiled = append(compiled, cap)
	}
	_ = roundIndex
	return compiled, nil
}

// compileCapture 编译单条捕获声明，返回编译结果与它声明的变量名。
func compileCapture(basePath string, index int, item *model.Capture) (*CompiledCapture, []string, error) {
	path := fmt.Sprintf("%s[%d]", basePath, index)

	if item.Key == "" {
		return nil, nil, fmt.Errorf("%s: key is required", path)
	}
	source, err := CompileSystemKey(path, item.Key, item.Field, item.Mode, item.Path, true)
	if err != nil {
		return nil, nil, err
	}
	asInt, err := captureAsInt(path, item.As)
	if err != nil {
		return nil, nil, err
	}

	// name / vars 二选一。
	hasName := item.Name != ""
	hasVars := len(item.Vars) > 0
	switch {
	case hasName && hasVars:
		return nil, nil, fmt.Errorf("%s: name and vars are mutually exclusive; use name for one value and vars for several", path)
	case !hasName && !hasVars:
		return nil, nil, fmt.Errorf("%s: declare the captured value with name (single) or vars (several)", path)
	}

	if item.Regex == "" {
		// 直取原始值：没有分组概念，因此不接受 vars / group。
		if hasVars {
			return nil, nil, fmt.Errorf("%s: vars requires regex; without regex the whole value is captured", path)
		}
		if item.Group != nil {
			return nil, nil, fmt.Errorf("%s: group requires regex; without regex the whole value is captured", path)
		}
		if err := validateVarName(path, item.Name); err != nil {
			return nil, nil, err
		}
		return &CompiledCapture{Source: source, Targets: []CaptureTarget{{Name: item.Name, Group: -1}}, AsInt: asInt},
			[]string{item.Name}, nil
	}

	re, err := regexp.Compile(item.Regex)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: invalid regex %q: %v", path, item.Regex, err)
	}
	groups := re.NumSubexp()
	if groups == 0 {
		return nil, nil, fmt.Errorf("%s: regex %q has no capture group; wrap the value in parentheses", path, item.Regex)
	}

	if hasName {
		if hasVars {
			return nil, nil, fmt.Errorf("%s: name and vars are mutually exclusive", path)
		}
		group := 1
		if item.Group != nil {
			group = *item.Group
		}
		if group < 1 || group > groups {
			return nil, nil, fmt.Errorf("%s: group %d is out of range; regex %q has %d capture groups", path, group, item.Regex, groups)
		}
		if err := validateVarName(path, item.Name); err != nil {
			return nil, nil, err
		}
		return &CompiledCapture{Source: source, Regex: re, Targets: []CaptureTarget{{Name: item.Name, Group: group}}, AsInt: asInt},
			[]string{item.Name}, nil
	}

	// 多值形态：vars 与 group 互斥，数量必须与括号数一致。
	if item.Group != nil {
		return nil, nil, fmt.Errorf("%s: vars and group are mutually exclusive; vars maps every capture group in order", path)
	}
	if len(item.Vars) != groups {
		return nil, nil, fmt.Errorf("%s: regex %q has %d capture groups but vars lists %d names",
			path, item.Regex, groups, len(item.Vars))
	}
	targets := make([]CaptureTarget, 0, len(item.Vars))
	names := make([]string, 0, len(item.Vars))
	for i, name := range item.Vars {
		if err := validateVarName(fmt.Sprintf("%s.vars[%d]", path, i), name); err != nil {
			return nil, nil, err
		}
		targets = append(targets, CaptureTarget{Name: name, Group: i + 1})
		names = append(names, name)
	}
	return &CompiledCapture{Source: source, Regex: re, Targets: targets, AsInt: asInt}, names, nil
}

// validateVarName 校验变量名形态与保留前缀。
func validateVarName(path, name string) error {
	if !varNamePattern.MatchString(name) {
		return fmt.Errorf("%s: invalid variable name %q; use letters, digits and underscore, starting with a letter or underscore", path, name)
	}
	return nil
}

// captureAsInt 校验 capture 的 as 字段：省略表示不转换，目前只接受 int。
func captureAsInt(path, as string) (bool, error) {
	switch as {
	case "":
		return false, nil
	case "int":
		return true, nil
	default:
		return false, fmt.Errorf("%s.as: capture only accepts as: int, got %q", path, as)
	}
}

// captureInteger 把捕获到的值转成整数：成功时返回 utils.Number（JSON number，序列化
// 后是裸数字），失败时返回 *CaptureValueError（点名变量、原值与 as）。
// 只接受十进制整数字符串或本来就是整数文本的数字；小数、科学计数法、布尔、
// 对象、数组一律报错——不静默变 0、也不回退成字符串。
func captureInteger(variable, as string, raw any) (any, error) {
	var text string
	switch typed := raw.(type) {
	case string:
		text = typed
	case utils.Number:
		text = string(typed)
	case json.Number:
		text = typed.String()
	case int:
		return utils.Number(strconv.Itoa(typed)), nil
	case int64:
		return utils.Number(strconv.FormatInt(typed, 10)), nil
	default:
		kind := describeJSONValue(raw)
		return nil, &CaptureValueError{Variable: variable, Raw: kind, As: as,
			Reason: fmt.Sprintf("%s value cannot be converted to an integer", kind)}
	}
	number, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		reason := fmt.Sprintf("%q is not a base-10 integer", text)
		if errors.Is(err, strconv.ErrRange) {
			reason = fmt.Sprintf("%q is out of range for a 64-bit integer", text)
		}
		return nil, &CaptureValueError{Variable: variable, Raw: text, As: as, Reason: reason}
	}
	return utils.Number(strconv.FormatInt(number, 10)), nil
}

// Evaluate 执行一条捕获：命中即把变量写进 vars。捕获失败（整条正则不匹配、
// 可选组未参与匹配）不报错，只是不写入（= missing），由使用处决定 default 或报错。
// as: int 时取到的每个值都要能转成整数，转不了返回 *CaptureValueError。
func (c *CompiledCapture) Evaluate(ctx *model.RequestContext, vars map[string]any) error {
	value, found, err := c.Source.Read(ctx)
	if err != nil {
		return fmt.Errorf("capture %s: %v", c.Source.String(), err)
	}
	if !found {
		return nil
	}
	if c.Regex == nil {
		// 直取：原值类型保留；as: int 时再转成整数。
		if c.AsInt {
			converted, err := captureInteger(c.Targets[0].Name, "int", value)
			if err != nil {
				return err
			}
			vars[c.Targets[0].Name] = converted
			return nil
		}
		vars[c.Targets[0].Name] = value
		return nil
	}
	text, ok := value.(string)
	if !ok {
		return fmt.Errorf("capture %s: value must be a string to apply a regex, got %s", c.Source.String(), describeJSONValue(value))
	}
	match := c.Regex.FindStringSubmatchIndex(text)
	if match == nil {
		return nil
	}
	for _, target := range c.Targets {
		// 组 0 是整条匹配；每个组占两个下标，-1 表示该组未参与匹配。
		// 未参与（含可选组 (a)? 未命中的情形）一律按 missing 处理，不写入空串——
		// 这也是不能用 FindStringSubmatch 的原因：它对「未参与」和「匹配到空串」
		// 都返回空串，两者无法区分。
		if target.Group < 0 || 2*target.Group+1 >= len(match) {
			continue
		}
		start, end := match[2*target.Group], match[2*target.Group+1]
		if start < 0 || end < 0 {
			continue
		}
		if c.AsInt {
			converted, err := captureInteger(target.Name, "int", text[start:end])
			if err != nil {
				return err
			}
			vars[target.Name] = converted
			continue
		}
		vars[target.Name] = text[start:end]
	}
	return nil
}

// DeclaredVars 返回一组捕获声明声明的全部变量名，用于悬空引用检查。
func DeclaredVars(captures []*CompiledCapture) map[string]bool {
	if len(captures) == 0 {
		return nil
	}
	names := make(map[string]bool, len(captures))
	for _, capture := range captures {
		for _, target := range capture.Targets {
			names[target.Name] = true
		}
	}
	return names
}

// CollectVarRefs 递归收集 YAML 节点里出现的 {var: X} 引用名（按出现顺序，可能重复）。
// 只识别「mapping 且含字符串字段 var」的形态，与 asOutputValueRef 的识别口径一致。
func CollectVarRefs(n *yaml.Node) []string {
	if n == nil {
		return nil
	}
	var refs []string
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			keyNode, valueNode := n.Content[i], n.Content[i+1]
			if keyNode.Kind == yaml.ScalarNode && keyNode.Tag == "!!str" && keyNode.Value == "var" &&
				valueNode.Kind == yaml.ScalarNode && valueNode.Tag == "!!str" && valueNode.Value != "" {
				refs = append(refs, valueNode.Value)
				continue
			}
		}
	}
	for _, child := range n.Content {
		refs = append(refs, CollectVarRefs(child)...)
	}
	return refs
}

// CheckVarRefs 校验一个 output 里的 {var: …} 引用都来自本 round 的捕获声明
// 或同一 output 里的 wait.payload 声明（extra）。
// 悬空引用必须在加载期报错：等到运行期才发现「变量永远取不到」代价高得多。
func CheckVarRefs(file string, base *yaml.Node, path string, captures []*CompiledCapture, extra ...string) error {
	refs := CollectVarRefs(base)
	if len(refs) == 0 {
		return nil
	}
	declared := DeclaredVars(captures)
	if len(extra) > 0 {
		if declared == nil {
			declared = make(map[string]bool, len(extra))
		}
		for _, name := range extra {
			declared[name] = true
		}
	}
	for _, name := range refs {
		if declared[name] {
			continue
		}
		return utils.NewPositionError(file, base, path,
			fmt.Sprintf("%s references capture variable %q, which this round does not declare in input.capture or bind with wait.payload", path, name))
	}
	return nil
}
