// Package workerprotocol 收口 worker 双向流的共享错误与协议限制。
package workerprotocol

import (
	"errors"
)

var (
	ErrQualification = errors.New("缺少可验证的节点资格证据")
	ErrIdentity      = errors.New("worker连接身份无效或已被替代")
	ErrSpoolFull     = errors.New("worker持久发送日志已达到容量上限")
	ErrProtocol      = errors.New("worker协议无效")
)

const (
	// RuntimeLogMaxBytes bounds a single on-demand runtime log response payload (256 KiB).
	RuntimeLogMaxBytes = 256 * 1024
	// RuntimeLogDefaultTailLines is the default number of trailing log lines fetched when omitted.
	RuntimeLogDefaultTailLines = 200
	// RuntimeLogMaxTailLines bounds the number of trailing log lines accepted per request.
	RuntimeLogMaxTailLines = 2000
	// RuntimePodLimit bounds the number of pod entries returned in a runtime log response.
	RuntimePodLimit = 32
	// RuntimePodEventLimit bounds the number of pod events returned per request.
	RuntimePodEventLimit = 100
	// RuntimePodEventMaxMessageBytes bounds each serialized Kubernetes event message.
	RuntimePodEventMaxMessageBytes = 1024
	// RuntimePodStatusMaxMessageBytes bounds container/condition status diagnostic text.
	RuntimePodStatusMaxMessageBytes = 512
)
