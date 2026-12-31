package runtimeconfig

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// ValidateMaterialized checks the Kubernetes objects produced from a snapshot.
func ValidateMaterialized(m Materialized) error {
	if len(m.Variables) > 200 {
		return fmt.Errorf("变量数量超过 200")
	}
	sensitive := make(map[string]bool, len(m.View.Variables))
	for _, v := range m.View.Variables {
		sensitive[v.Name] = v.Sensitive
	}
	secretSize, configSize, total := 0, 0, 0
	for name, value := range m.Variables {
		total += len(value)
		if !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
			return fmt.Errorf("变量值格式无效")
		}
		if len(value) > 64<<10 {
			return fmt.Errorf("变量值超过 64KiB")
		}
		if sensitive[name] {
			secretSize += len("env-") + len(name) + len(value)
		}
	}
	for i, file := range m.View.Files {
		total += len(m.Files[file.Path])
		size := len(fmt.Sprintf("file-%d", i)) + len(m.Files[file.Path])
		if file.Sensitive {
			secretSize += size
		} else {
			configSize += size
		}
	}
	if total > 2<<20 {
		return fmt.Errorf("配置内容总量超过2MiB")
	}
	if secretSize > 900<<10 {
		return fmt.Errorf("Secret配置过大")
	}
	if configSize > 900<<10 {
		return fmt.Errorf("ConfigMap配置过大")
	}
	return nil
}
