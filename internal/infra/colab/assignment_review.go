package colab

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

func validPublicOperation(name string) bool {
	parts := strings.Split(name, "/")
	if len(parts) < 2 || parts[0] != "operations" {
		return false
	}
	for _, part := range parts {
		if !publicResourceSegment.MatchString(part) {
			return false
		}
	}
	return true
}

// PublicOperationPending 单次查询创建操作，不能将仍在排队的请求当作已拒绝。
func (c *Client) PublicOperationPending(ctx context.Context, token, name string) (bool, error) {
	if !c.publicV1Beta || !validPublicOperation(name) {
		return false, ErrInvalidAllocationReply
	}
	var op publicOperation
	if err := c.publicRequest(ctx, http.MethodGet, "/v1/"+name, nil, token, nil, &op); err != nil {
		return false, err
	}
	if op.Name != name {
		return false, ErrInvalidAllocationReply
	}
	return !op.Done, nil
}

// LookupNotebookAssignment 仅做旧接口第一步，只接受对应笔记本已分配的实例。禁止在核对中发起 POST。
func (c *Client) LookupNotebookAssignment(ctx context.Context, token, hash, accel string) (*ListedAssignment, error) {
	if c.publicV1Beta || ValidateNotebookHash(hash) != nil || accel == "" {
		return nil, ErrInvalidAllocationReply
	}
	raw, err := c.doTunnelRequest(ctx, http.MethodGet, "/tun/m/assign", url.Values{"nbh": {hash}, "accelerator": {ToAccelerator(accel)}, "variant": {"GPU"}}, nil, token)
	if err != nil {
		return nil, err
	}
	var reply struct {
		Hash        string           `json:"nbh"`
		Endpoint    string           `json:"endpoint"`
		Accelerator string           `json:"acc"`
		Proxy       RuntimeProxyInfo `json:"runtimeProxyInfo"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, fmt.Errorf("%w：无法读取笔记本回执", ErrInvalidAllocationReply)
	}
	if reply.Hash != "" && reply.Hash != hash {
		return nil, ErrInvalidAllocationReply
	}
	if strings.TrimSpace(reply.Endpoint) == "" {
		return nil, nil
	}
	return &ListedAssignment{Endpoint: strings.TrimSpace(reply.Endpoint), Accelerator: reply.Accelerator, RuntimeProxyInfo: reply.Proxy}, nil
}
