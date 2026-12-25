package buildrunner

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
)

// RegistrySecrets 校验 dockerconfig 只含固定 auths 形态，并返回需要从构建输出脱敏的已知明文
// （整份配置、auth 及其 base64 解码形态、密码、令牌）。
func RegistrySecrets(data []byte) ([][]byte, error) { return registrySecrets(data) }

func registrySecrets(data []byte) ([][]byte, error) {
	var config struct {
		Auths map[string]struct{ Auth, Username, Password, IdentityToken, RegistryToken string } `json:"auths"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil || len(config.Auths) == 0 {
		return nil, fmt.Errorf("registry auth只允许固定auths，不允许凭据helper执行器")
	}
	secrets := [][]byte{data}
	for _, a := range config.Auths {
		for _, value := range []string{a.Auth, a.Password, a.IdentityToken, a.RegistryToken} {
			if value != "" {
				secrets = append(secrets, []byte(value))
			}
		}
		if a.Auth != "" {
			decoded, err := base64.StdEncoding.DecodeString(a.Auth)
			if err != nil {
				return nil, ErrInvalid
			}
			secrets = append(secrets, decoded)
			if _, password, ok := strings.Cut(string(decoded), ":"); ok && password != "" {
				secrets = append(secrets, []byte(password))
			}
		}
	}
	return secrets, nil
}

func resultMetadata(data []byte) ([]byte, error) {
	if len(data) > 1<<20 {
		return nil, fmt.Errorf("BuildKit metadata过大")
	}
	var metadata struct {
		Digest string `json:"containerimage.digest"`
	}
	if err := json.Unmarshal(data, &metadata); err != nil || !digestPattern.MatchString(metadata.Digest) {
		return nil, fmt.Errorf("BuildKit metadata缺少digest")
	}
	compact, _ := json.Marshal(metadata)
	return compact, nil
}

// HostBuildDigest 解析宿主构建 metadata 的可信 digest（containerimage.digest），
// 供 workerexec 宿主构建路径复用同一摘要契约；绝不从日志文本推断。
func HostBuildDigest(data []byte) (string, error) {
	compact, err := resultMetadata(data)
	if err != nil {
		return "", err
	}
	var metadata struct {
		Digest string `json:"containerimage.digest"`
	}
	_ = json.Unmarshal(compact, &metadata)
	return metadata.Digest, nil
}
