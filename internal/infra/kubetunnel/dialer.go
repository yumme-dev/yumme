package kubetunnel

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
)

var portForwardRequestSeq atomic.Uint64

// newSPDYPortForwardDialer returns the production PortForwardDialer using
// client-go SPDY against POST /api/v1/namespaces/{ns}/pods/{pod}/portforward.
// It streams bytes directly to the target container port without opening any
// listening socket on the worker host.
func newSPDYPortForwardDialer(client kubernetes.Interface, restConfig *rest.Config) PortForwardDialer {
	return func(ctx context.Context, namespace, podName string, port int32) (io.ReadWriteCloser, error) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		transport, upgrader, err := spdy.RoundTripperFor(restConfig)
		if err != nil {
			return nil, fmt.Errorf("kubetunnel: build SPDY transport: %w", err)
		}
		httpClient := &http.Client{Transport: transport}
		targetURL := client.CoreV1().RESTClient().Post().
			Resource("pods").
			Namespace(namespace).
			Name(podName).
			SubResource("portforward").
			URL()

		dialer := spdy.NewDialer(upgrader, httpClient, http.MethodPost, targetURL)
		conn, protocol, err := dialer.Dial(portforward.PortForwardProtocolV1Name)
		if err != nil {
			return nil, fmt.Errorf("kubetunnel: dial portforward: %w", err)
		}
		if protocol != portforward.PortForwardProtocolV1Name {
			_ = conn.Close()
			return nil, fmt.Errorf("kubetunnel: unexpected portforward protocol %q", protocol)
		}

		requestID := strconv.FormatUint(portForwardRequestSeq.Add(1), 10)
		portStr := strconv.Itoa(int(port))

		errHeaders := http.Header{}
		errHeaders.Set(corev1.StreamType, corev1.StreamTypeError)
		errHeaders.Set(corev1.PortHeader, portStr)
		errHeaders.Set(corev1.PortForwardRequestIDHeader, requestID)
		errStream, err := conn.CreateStream(errHeaders)
		if err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("kubetunnel: create error stream: %w", err)
		}

		dataHeaders := http.Header{}
		dataHeaders.Set(corev1.StreamType, corev1.StreamTypeData)
		dataHeaders.Set(corev1.PortHeader, portStr)
		dataHeaders.Set(corev1.PortForwardRequestIDHeader, requestID)
		dataStream, err := conn.CreateStream(dataHeaders)
		if err != nil {
			_ = errStream.Close()
			_ = conn.Close()
			return nil, fmt.Errorf("kubetunnel: create data stream: %w", err)
		}

		// Drain the error stream so the apiserver never blocks waiting to flush it.
		go func() {
			_, _ = io.Copy(io.Discard, errStream)
		}()

		return &spdyStream{
			conn:      conn,
			data:      dataStream,
			errStream: errStream,
		}, nil
	}
}

type spdyStream struct {
	conn          httpstream.Connection
	data          httpstream.Stream
	errStream     httpstream.Stream
	dataCloseOnce sync.Once
	closeOnce     sync.Once
}

func (s *spdyStream) Read(p []byte) (int, error) {
	return s.data.Read(p)
}

func (s *spdyStream) Write(p []byte) (int, error) {
	return s.data.Write(p)
}

// CloseWrite closes the SPDY data stream to deliver a half-close FIN to the
// target pod while keeping errStream and conn alive until Close runs.
func (s *spdyStream) CloseWrite() error {
	var err error
	s.dataCloseOnce.Do(func() {
		err = s.data.Close()
	})
	return err
}

func (s *spdyStream) Close() error {
	var err error
	s.closeOnce.Do(func() {
		err = s.CloseWrite()
		_ = s.errStream.Close()
		_ = s.conn.Close()
	})
	return err
}
