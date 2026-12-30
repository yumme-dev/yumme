package objectstore

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// Config 描述 S3 兼容对象存储。凭据只来自实例配置，推荐环境变量。
type Config struct {
	// Endpoint 是 S3 API 的根地址，如 https://rustfs.example.com:9000。
	Endpoint string
	// Region 默认 us-east-1。RustFS 等自托管存储不校验区域，但签名需要一个值。
	Region    string
	Bucket    string
	AccessKey string
	SecretKey string
	// AllowLocalHTTP 仅供开发：允许回环地址使用 http。其余地址必须使用 https。
	AllowLocalHTTP bool
	// TLSConfig 用于自签名或私有 CA 的存储端点；不得关闭证书校验。
	// 设置 HTTPClient 后不得再设置：TLS 策略由自定义客户端全权负责。
	TLSConfig *tls.Config
	Timeout   time.Duration
	// PathStyle 控制寻址风格；nil 与 true 等价（RustFS 等自托管存储要求路径风格）。
	PathStyle *bool
	// Prefix 是所有对象键的公共前缀，可为空。传入值允许带首尾斜杠，保存时归一化：
	// 去掉首尾斜杠后，段不能为空、"."、".."，不接受反斜杠、控制字符和集合外的字符
	// （字母、数字、"-"、"_"、"."、"/"）。读写会自动拼接前缀，List 返回的键会剥离前缀。
	Prefix string
	// HTTPClient 可选地替换内置传输（例如 netguard 生成的出站客户端，用于强制
	// SSRF/TLS 边界）。设置后出站协议策略由该客户端负责：NewS3 不再检查
	// AllowLocalHTTP，只校验端点形态（有主机、无凭据/查询/片段）；TLSConfig
	// 与 Timeout 的传输层设置同样交给该客户端。
	HTTPClient *http.Client
}

const (
	// 分片上传顺序读流，内存中只缓冲一片，峰值约为 partSize。
	// 源码归档上限 256 MiB，16 MiB 分片最多 16 片，远低于 S3 的 10000 片上限；
	// 也高于 S3 要求的 5 MiB 最小分片。
	partSize = 16 << 20
	// Put 先读入至多 headSize 字节：读到结尾的小对象（启动探针、小源码包）只分配这么多，
	// 不为每个请求预分配整片；更大的对象再换成 partSize 的缓冲。
	headSize = 256 << 10
	// maxParts 是 S3 分片上传的上限。
	maxParts = 10000
	// 探针对象用于 Check，不与业务键冲突。
	probePrefix = ".probe/"
)

var bucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// NormalizePrefix 归一化并校验可选的键前缀：允许调用方带首尾斜杠，返回不带首尾
// 斜杠的规范形式；空前缀返回空串。段为空、"."、".."，或含反斜杠、控制字符、集合
// 外字符（字母、数字、"-"、"_"、"."、"/" 之外）时返回 ErrInvalid，防止配置值把
// 业务键拼接成路径回退或把前缀伪装成别的桶位置。
func NormalizePrefix(prefix string) (string, error) {
	normalized := strings.Trim(prefix, "/")
	if normalized == "" {
		return "", nil
	}
	if len(normalized) > 1024 || strings.Contains(normalized, "\\") {
		return "", fmt.Errorf("%w: 前缀不能超过 1024 字节，且不能包含反斜杠", ErrInvalid)
	}
	for _, r := range normalized {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("%w: 前缀不能包含控制字符", ErrInvalid)
		}
	}
	for _, segment := range strings.Split(normalized, "/") {
		if segment == "." || segment == ".." {
			return "", fmt.Errorf("%w: 前缀的每一段都不能是 . 或 ..", ErrInvalid)
		}
		if segment == "" {
			return "", fmt.Errorf("%w: 前缀不能包含连续或首尾的斜杠", ErrInvalid)
		}
		for _, r := range segment {
			if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_' && r != '.' {
				return "", fmt.Errorf("%w: 前缀只能包含字母、数字、-、_ 和 .", ErrInvalid)
			}
		}
	}
	return normalized, nil
}

// S3 是基于 AWS SDK for Go v2 的 Store 实现。RustFS 要求路径风格寻址。
// 上传不使用 SDK 的 feature/s3/manager（已被官方弃用，替代品 transfermanager 仍是 v0.x），
// 只依赖稳定的 service/s3 底层接口。
type S3 struct {
	client  *s3.Client
	bucket  string
	prefix  string
	timeout time.Duration
	http    *http.Client
}

var _ Store = (*S3)(nil)

// NewS3 校验配置并创建客户端，不发起网络请求；用 Check 验证桶可用。
func NewS3(config Config) (*S3, error) {
	prefix, err := NormalizePrefix(config.Prefix)
	if err != nil {
		return nil, err
	}
	endpoint, err := url.Parse(config.Endpoint)
	// 配置错误是首次安装时最常见的失败，所以每一类都给出可操作的原因；文本固定，不回显配置值。
	if err != nil || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") {
		return nil, fmt.Errorf("%w: 端点必须是形如 https://主机:端口 的根地址，不含路径、凭据、查询参数和片段", ErrInvalid)
	}
	switch endpoint.Scheme {
	case "https":
	case "http":
		// 自定义 HTTPClient（如 netguard 出站客户端）全权负责协议策略：这里的
		// 形态校验只确认端点有主机且不带凭据/查询/片段，不再检查 AllowLocalHTTP。
		if config.HTTPClient == nil {
			ip := net.ParseIP(endpoint.Hostname())
			if !config.AllowLocalHTTP || (endpoint.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback())) {
				return nil, fmt.Errorf("%w: 对象存储端点必须使用 HTTPS，仅显式开发模式允许本机 HTTP", ErrInvalid)
			}
		}
	default:
		return nil, fmt.Errorf("%w: 端点协议必须是 https", ErrInvalid)
	}
	if config.HTTPClient != nil && config.TLSConfig != nil {
		return nil, fmt.Errorf("%w: 使用自定义 HTTPClient 时不能同时设置 TLSConfig，TLS 策略由该客户端负责", ErrInvalid)
	}
	if !bucketPattern.MatchString(config.Bucket) {
		return nil, fmt.Errorf("%w: 桶名必须是 3 到 63 位的小写字母、数字、点和连字符，且以字母或数字开头和结尾", ErrInvalid)
	}
	if config.AccessKey == "" || config.SecretKey == "" {
		return nil, fmt.Errorf("%w: 必须同时提供访问密钥 ID 和访问密钥", ErrInvalid)
	}
	region := config.Region
	if region == "" {
		region = "us-east-1"
	}
	timeout := config.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	if timeout < time.Second || timeout > 10*time.Minute {
		return nil, fmt.Errorf("%w: 超时必须在 1 秒到 10 分钟之间", ErrInvalid)
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if config.TLSConfig != nil {
		tlsConfig = config.TLSConfig.Clone()
		if tlsConfig.InsecureSkipVerify {
			return nil, fmt.Errorf("%w: 不允许关闭证书校验", ErrInvalid)
		}
		if tlsConfig.MinVersion < tls.VersionTLS12 {
			tlsConfig.MinVersion = tls.VersionTLS12
		}
	}
	// 不继承环境代理：控制面访问对象存储不应经过外部代理。读写大对象不设整体超时，
	// 由调用方的 context 控制；这里只限制建连、握手与响应头。传入自定义 HTTPClient
	// （如 netguard 出站客户端）时直接使用它，出站策略与 TLS 全部交给该客户端。
	httpClient := config.HTTPClient
	if httpClient == nil {
		transport := &http.Transport{
			Proxy:                 nil,
			DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSClientConfig:       tlsConfig,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: timeout,
			IdleConnTimeout:       30 * time.Second,
			MaxIdleConns:          8,
			MaxIdleConnsPerHost:   8,
			ForceAttemptHTTP2:     true,
		}
		httpClient = &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	usePathStyle := config.PathStyle == nil || *config.PathStyle
	client := s3.NewFromConfig(aws.Config{
		Region:      region,
		Credentials: aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(config.AccessKey, config.SecretKey, "")),
		HTTPClient:  httpClient,
		// 只在 API 要求时才计算请求校验和，避免对不识别新版默认校验和的存储端点失败；
		// 内容完整性由控制面的 SHA-256 校验保证。
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}, func(options *s3.Options) {
		options.BaseEndpoint = aws.String(strings.TrimRight(config.Endpoint, "/"))
		options.UsePathStyle = usePathStyle
	})
	return &S3{client: client, bucket: config.Bucket, prefix: prefix, timeout: timeout, http: httpClient}, nil
}

// Close 释放空闲连接。
func (s *S3) Close() { s.http.CloseIdleConnections() }

// objectKey maps a caller-facing logical key onto the configured prefix. The
// logical key keeps its existing validation, so callers see identical errors
// with and without a prefix; the joined key is validated again so a prefix
// can never push a key past the 1024-byte S3 limit.
func (s *S3) objectKey(key string) (string, error) {
	if !validKey(key) {
		return "", ErrInvalid
	}
	physical := key
	if s.prefix != "" {
		physical = s.prefix + "/" + key
	}
	if !validKey(physical) {
		return "", ErrInvalid
	}
	return physical, nil
}

// listPrefix maps a caller-facing List prefix onto the configured prefix and
// re-validates the joined length.
func (s *S3) listPrefix(prefix string) (string, error) {
	if strings.ContainsRune(prefix, 0) || len(prefix) > 1024 {
		return "", ErrInvalid
	}
	joined := prefix
	if s.prefix != "" {
		joined = s.prefix + "/" + prefix
	}
	if len(joined) > 1024 {
		return "", ErrInvalid
	}
	return joined, nil
}

// Put 顺序读取 body：不足一片按单次 PutObject 上传，否则用分片上传。
// SDK 的 PutObject 对不可回退的流要求 TLS 与尾部校验和，所以每一片先读进内存，
// 再以可回退的 bytes.Reader 发送，HTTP 与 HTTPS 下行为一致。内存峰值约一片，
// 小对象只分配自身大小（至多 headSize）。
// 总长度事先未知，上限由调用方用 io.LimitReader 约束。
func (s *S3) Put(ctx context.Context, key string, body io.Reader) (int64, error) {
	key, err := s.objectKey(key)
	if err != nil || body == nil {
		return 0, ErrInvalid
	}
	head := make([]byte, headSize)
	n, eof, err := readFull(body, head)
	if err != nil {
		return 0, err
	}
	if eof {
		return s.putSingle(ctx, key, head[:n])
	}
	// 内容不止一小块：换成整片缓冲，把已读到的部分带进去继续读满。
	buffer := make([]byte, partSize)
	copy(buffer, head[:n])
	more, eof, err := readFull(body, buffer[n:])
	if err != nil {
		return 0, err
	}
	if eof {
		return s.putSingle(ctx, key, buffer[:n+more])
	}
	return s.putMultipart(ctx, key, body, buffer)
}

// putSingle 用单次 PutObject 上传不足一片的内容，对象在响应成功后才可见。
func (s *S3) putSingle(ctx context.Context, key string, data []byte) (int64, error) {
	if _, err := s.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key), Body: bytes.NewReader(data)}); err != nil {
		return 0, mapError(err)
	}
	return int64(len(data)), nil
}

// readFull 尽量把 buffer 读满，返回读到的字节数以及是否遇到了流的结尾。只有 io.EOF 才算结尾：
// body 自己返回的其它错误（包括 io.ErrUnexpectedEOF，net/http 在客户端中途断开时请求体就返回它）
// 一律是失败，不能当作“内容到此为止”。这一点与 io.ReadFull 不同，后者会把读到一部分后遇到的 EOF
// 和 body 自己的 ErrUnexpectedEOF 都报成 ErrUnexpectedEOF，无法区分。
func readFull(reader io.Reader, buffer []byte) (n int, eof bool, err error) {
	emptyReads := 0
	for n < len(buffer) {
		read, readErr := reader.Read(buffer[n:])
		n += read
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return n, true, nil
			}
			return n, false, readErr
		}
		if read == 0 {
			// 契约不鼓励返回 (0, nil)，但不能因此原地空转。
			if emptyReads++; emptyReads >= 100 {
				return n, false, io.ErrNoProgress
			}
			continue
		}
		emptyReads = 0
	}
	return n, false, nil
}

// putMultipart 的 first 已读满一片。任何失败都终止分片上传，避免未完成分片残留占用存储。
func (s *S3) putMultipart(ctx context.Context, key string, body io.Reader, first []byte) (written int64, err error) {
	created, err := s.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil {
		return 0, mapError(err)
	}
	uploadID := created.UploadId
	defer func() {
		if err == nil {
			return
		}
		// 失败常由 ctx 取消引起，终止必须使用独立的、带超时的 context。
		abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.timeout)
		defer cancel()
		_, _ = s.client.AbortMultipartUpload(abortCtx, &s3.AbortMultipartUploadInput{Bucket: aws.String(s.bucket), Key: aws.String(key), UploadId: uploadID})
	}()
	var parts []types.CompletedPart
	buffer := first
	// 每轮上传当前缓冲，再读下一片；读到 0 字节说明内容已全部上传。
	// 不足一片的末片与整片走同一条路径，总长恰为 partSize 整数倍时末轮读到 0 字节结束。
	for number := int32(1); len(buffer) > 0; number++ {
		if number > maxParts {
			return 0, ErrInvalid
		}
		part, uploadErr := s.client.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String(s.bucket), Key: aws.String(key), UploadId: uploadID, PartNumber: aws.Int32(number), Body: bytes.NewReader(buffer)})
		if uploadErr != nil {
			return 0, mapError(uploadErr)
		}
		parts = append(parts, types.CompletedPart{ETag: part.ETag, PartNumber: aws.Int32(number)})
		written += int64(len(buffer))
		next := buffer[:cap(buffer)]
		n, _, readErr := readFull(body, next)
		if readErr != nil {
			return 0, readErr
		}
		buffer = next[:n]
	}
	if _, completeErr := s.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String(s.bucket), Key: aws.String(key), UploadId: uploadID, MultipartUpload: &types.CompletedMultipartUpload{Parts: parts}}); completeErr != nil {
		return 0, mapError(completeErr)
	}
	return written, nil
}

func (s *S3) Open(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	key, err := s.objectKey(key)
	if err != nil {
		return nil, 0, err
	}
	output, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil {
		return nil, 0, mapError(err)
	}
	return output.Body, aws.ToInt64(output.ContentLength), nil
}

func (s *S3) Stat(ctx context.Context, key string) (Info, error) {
	logical := key
	key, err := s.objectKey(key)
	if err != nil {
		return Info{}, err
	}
	output, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil {
		return Info{}, mapError(err)
	}
	// 返回调用方传入的逻辑键，与 List 的剥离行为保持一致。
	return Info{Key: logical, Size: aws.ToInt64(output.ContentLength), LastModified: aws.ToTime(output.LastModified)}, nil
}

// Copy 使用服务端复制，内容不经过控制面。单次 CopyObject 上限 5 GiB，远高于源码归档上限。
// 源和目标都会先映射到配置的前缀。
func (s *S3) Copy(ctx context.Context, source, destination string) error {
	source, err := s.objectKey(source)
	if err != nil {
		return err
	}
	destination, err2 := s.objectKey(destination)
	if err2 != nil {
		return err2
	}
	// CopySource 形如 bucket/key，必须 URL 编码；按段编码以保留路径分隔符。
	segments := strings.Split(s.bucket+"/"+source, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	if _, err := s.client.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(destination), CopySource: aws.String(strings.Join(segments, "/"))}); err != nil {
		return mapError(err)
	}
	return nil
}

func (s *S3) Delete(ctx context.Context, key string) error {
	key, err := s.objectKey(key)
	if err != nil {
		return err
	}
	if _, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)}); err != nil {
		if errors.Is(mapError(err), ErrNotFound) {
			return nil
		}
		return mapError(err)
	}
	return nil
}

func (s *S3) List(ctx context.Context, prefix string, fn func(Info) error) error {
	prefix, err := s.listPrefix(prefix)
	if err != nil {
		return err
	}
	pager := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{Bucket: aws.String(s.bucket), Prefix: aws.String(prefix)})
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return mapError(err)
		}
		for _, object := range page.Contents {
			// 返回给调用方的键剥离配置前缀，调用方看到的键与写入时一致；空前缀
			// 不能裁剪，否则会把对象键自身的首段误当配置前缀剥掉。
			key := aws.ToString(object.Key)
			if s.prefix != "" {
				key = strings.TrimPrefix(key, s.prefix+"/")
			}
			if err := fn(Info{Key: key, Size: aws.ToInt64(object.Size), LastModified: aws.ToTime(object.LastModified)}); err != nil {
				return err
			}
		}
	}
	return nil
}

// Check 不创建桶：桶由安装方预先创建并设置访问策略，避免凭据拥有建桶权限，
// 也避免配置错误的桶名被悄悄新建。探针对象写入后读回比对再删除。
func (s *S3) Check(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*s.timeout)
	defer cancel()
	if _, err := s.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(s.bucket)}); err != nil {
		return checkFailure(err)
	}
	key := probePrefix + fmt.Sprintf("%d", time.Now().UnixNano())
	payload := []byte("yumme-objectstore-probe")
	if _, err := s.Put(ctx, key, bytes.NewReader(payload)); err != nil {
		return fmt.Errorf("%w: 探针写入失败，检查凭据是否有对象写入权限", err)
	}
	reader, size, err := s.Open(ctx, key)
	if err != nil {
		_ = s.Delete(ctx, key)
		return fmt.Errorf("%w: 探针读取失败，检查凭据是否有对象读取权限", err)
	}
	data, readErr := io.ReadAll(io.LimitReader(reader, int64(len(payload))+1))
	_ = reader.Close()
	deleteErr := s.Delete(ctx, key)
	if readErr != nil || size != int64(len(payload)) || !bytes.Equal(data, payload) {
		return fmt.Errorf("%w: 探针读回内容不一致", ErrUnavailable)
	}
	if deleteErr != nil {
		return fmt.Errorf("%w: 探针删除失败，检查凭据是否有对象删除权限", deleteErr)
	}
	return nil
}

// checkFailure 把 HeadBucket 的失败归为可操作的启动失败原因。它会原样出现在启动错误里，
// 所以只使用固定词句，不带出端点、请求 ID 或凭据。调用方主动取消时原样返回。
func checkFailure(err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	var verification *tls.CertificateVerificationError
	var unknownAuthority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	var response *awshttp.ResponseError
	// 传输层失败（拒绝连接、握手失败）同样会被 SDK 包成 ResponseError，但状态码为 0，
	// 不能当作服务端返回了状态。
	status := 0
	if errors.As(err, &response) {
		status = response.HTTPStatusCode()
	}
	var reason string
	switch {
	// 证书错误要先于网络错误判断：TLS 握手失败同样是 net.Error。
	case errors.As(err, &verification), errors.As(err, &unknownAuthority), errors.As(err, &hostname), errors.As(err, &invalid):
		reason = "端点证书校验失败：私有 CA 签发的证书需要在控制面进程里用 SSL_CERT_FILE 信任该 CA，证书的主机名也必须与端点一致"
	case status == http.StatusNotFound:
		reason = "桶不存在：桶必须由安装方预先创建，控制面不会创建"
	case status == http.StatusForbidden || status == http.StatusUnauthorized:
		reason = "凭据无效、无权访问该桶，或控制面与存储的时钟相差过大"
	case status != 0:
		reason = fmt.Sprintf("端点返回了非预期的状态 %d", status)
	default:
		// 没有收到任何响应：拒绝连接、超时或网络不通。
		reason = "无法连接对象存储端点：检查地址、端口、网络与防火墙"
	}
	return fmt.Errorf("%w: %s", ErrUnavailable, reason)
}

// validKey 只接受控制面自己生成的键：非空、无前导斜杠、无控制字符与路径回退段。
func validKey(key string) bool {
	if key == "" || len(key) > 1024 || strings.HasPrefix(key, "/") || strings.ContainsAny(key, "\x00\r\n\\") {
		return false
	}
	for _, part := range strings.Split(key, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// mapError 把 SDK 错误归一为本包的错误，不向上泄露端点地址、请求 ID 或凭据相关文本。
func mapError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var noSuchKey *types.NoSuchKey
	var notFound *types.NotFound
	if errors.As(err, &noSuchKey) || errors.As(err, &notFound) {
		return ErrNotFound
	}
	var apiError smithy.APIError
	if errors.As(err, &apiError) {
		switch apiError.ErrorCode() {
		case "NoSuchKey", "NotFound":
			return ErrNotFound
		}
	}
	return ErrUnavailable
}
