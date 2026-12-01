package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// maxAliasExpansions 是 YAML 别名展开次数的上限，防止层层嵌套的别名造成指数级展开。
const maxAliasExpansions = 100

// checkFile 读取并解析待校验文件，再按 schema 校验。返回的 error 只表示文件无法读取；
// 文件内容的问题（包括 YAML 或 JSON 解析失败与重复键）都作为 violation 返回。
func checkFile(s *schema, path string) ([]violation, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	instance, problems := decodeInstance(path, data)
	if len(problems) > 0 {
		return problems, nil
	}
	return s.validate(instance), nil
}

// decodeInstance 把文件内容解析为 JSON 数据模型：扩展名为 .json 时按 JSON 解析，其余按 YAML 解析，
// 与 SDK 官方校验脚本的判断方式相同。
func decodeInstance(path string, data []byte) (any, []violation) {
	if strings.EqualFold(filepath.Ext(path), ".json") {
		return decodeJSON(data)
	}
	return decodeYAML(data)
}

// decodeJSON 用 encoding/json 解析，数值为 float64。与 SDK 官方校验脚本的 JSON.parse 一样，
// 不检查 JSON 对象中的重复键（后出现的值生效）。
func decodeJSON(data []byte) (any, []violation) {
	var v any
	err := json.Unmarshal(data, &v)
	if err == nil {
		return v, nil
	}
	msg := "JSON 解析失败：" + err.Error()
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	switch {
	case errors.As(err, &syntaxErr):
		msg = fmt.Sprintf("第 %d 行：%s", lineAt(data, syntaxErr.Offset), msg)
	case errors.As(err, &typeErr):
		msg = fmt.Sprintf("第 %d 行：%s", lineAt(data, typeErr.Offset), msg)
	}
	return nil, []violation{{path: "$", keyword: "json", message: msg}}
}

// lineAt 返回字节偏移所在的行号（从 1 开始）。
func lineAt(data []byte, offset int64) int {
	offset = max(0, min(offset, int64(len(data))))
	return 1 + bytes.Count(data[:offset], []byte("\n"))
}

// decodeYAML 用 gopkg.in/yaml.v3 读取 YAML 并转成 JSON 数据模型。文件只能含一个文档；同一映射中的重复键
// 一律拒绝（值相同也不行），每处重复都报告字段路径与行号。
func decodeYAML(data []byte) (any, []violation) {
	fail := func(msg string) (any, []violation) {
		return nil, []violation{{path: "$", keyword: "yaml", message: msg}}
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return fail("文件中没有 YAML 文档")
		}
		return fail("YAML 解析失败：" + err.Error())
	}
	var next yaml.Node
	switch err := dec.Decode(&next); {
	case errors.Is(err, io.EOF):
	case err != nil:
		return fail("YAML 解析失败：" + err.Error())
	default:
		return fail(fmt.Sprintf("第 %d 行：文件含多个 YAML 文档，只允许一个", next.Line))
	}
	c := &yamlConverter{expanding: map[*yaml.Node]bool{}}
	v := c.value(&doc, "$")
	return v, c.problems
}

// yamlConverter 把 yaml.v3 的节点树转成 JSON 数据模型，同时收集结构问题。
type yamlConverter struct {
	expanding map[*yaml.Node]bool // 正在展开的别名，用于发现引用了自身的锚点
	aliases   int                 // 已展开的别名次数
	problems  []violation
}

func (c *yamlConverter) problemf(n *yaml.Node, path, format string, args ...any) {
	c.problems = append(c.problems, violation{
		path:    path,
		keyword: "yaml",
		message: fmt.Sprintf("第 %d 行：", n.Line) + fmt.Sprintf(format, args...),
	})
}

func (c *yamlConverter) value(n *yaml.Node, path string) any {
	switch n.Kind {
	case yaml.DocumentNode:
		if len(n.Content) == 0 {
			return nil
		}
		return c.value(n.Content[0], path)
	case yaml.AliasNode:
		return c.alias(n, path)
	case yaml.MappingNode:
		return c.mapping(n, path)
	case yaml.SequenceNode:
		items := make([]any, len(n.Content))
		for i, item := range n.Content {
			items[i] = c.value(item, indexPath(path, i))
		}
		return items
	case yaml.ScalarNode:
		return c.scalar(n, path)
	}
	c.problemf(n, path, "无法识别的 YAML 节点")
	return nil
}

func (c *yamlConverter) alias(n *yaml.Node, path string) any {
	if c.expanding[n] {
		c.problemf(n, path, "别名 *%s 引用了包含它自身的锚点", n.Value)
		return nil
	}
	c.aliases++
	if c.aliases > maxAliasExpansions {
		if c.aliases == maxAliasExpansions+1 {
			c.problemf(n, path, "别名展开超过 %d 次", maxAliasExpansions)
		}
		return nil
	}
	c.expanding[n] = true
	defer delete(c.expanding, n)
	return c.value(n.Alias, path)
}

func (c *yamlConverter) mapping(n *yaml.Node, path string) any {
	obj := make(map[string]any, len(n.Content)/2)
	firstLine := make(map[string]int, len(n.Content)/2)
	for i := 0; i+1 < len(n.Content); i += 2 {
		keyNode, valueNode := n.Content[i], n.Content[i+1]
		key, ok := c.key(keyNode, path)
		if !ok {
			continue
		}
		at := childPath(path, key)
		if line, dup := firstLine[key]; dup {
			c.problemf(keyNode, at, "重复的键 %s，首次出现在第 %d 行", strconv.Quote(key), line)
			continue
		}
		firstLine[key] = keyNode.Line
		obj[key] = c.value(valueNode, at)
	}
	return obj
}

// key 取映射键的原文。合并键 << 也按普通键处理，与 SDK 官方校验器所用的 YAML 1.2 核心 schema 一致。
func (c *yamlConverter) key(n *yaml.Node, path string) (string, bool) {
	k := n
	if k.Kind == yaml.AliasNode && k.Alias != nil {
		k = k.Alias
	}
	if k.Kind != yaml.ScalarNode {
		c.problemf(n, path, "映射的键必须是标量：JSON 对象的键只能是字符串")
		return "", false
	}
	return k.Value, true
}

// scalar 按 yaml.v3 的标签识别 null、布尔与数值；其余标量（包括时间戳样式的值）一律保留原文作为字符串。
func (c *yamlConverter) scalar(n *yaml.Node, path string) any {
	switch n.ShortTag() {
	case "!!null":
		return nil
	case "!!bool":
		var b bool
		if err := n.Decode(&b); err != nil {
			c.problemf(n, path, "无法解析布尔值 %s", strconv.Quote(n.Value))
			return nil
		}
		return b
	case "!!int", "!!float":
		var f float64
		if err := n.Decode(&f); err != nil {
			c.problemf(n, path, "无法解析数值 %s", strconv.Quote(n.Value))
			return nil
		}
		if math.IsInf(f, 0) || math.IsNaN(f) {
			c.problemf(n, path, "JSON 不能表示非有限数值 %s", n.Value)
			return nil
		}
		return f
	}
	return n.Value
}
