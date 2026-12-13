// Package proxmox is a minimal Proxmox VE REST client covering what we need for LXC.
package proxmox

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type Client struct {
	base string
	auth string
	hc   *http.Client
}

type Options struct {
	URL, TokenID, TokenSecret string
	InsecureTLS               bool
	CAFile                    string
}

func New(o Options) (*Client, error) {
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if o.InsecureTLS {
		tlsCfg.InsecureSkipVerify = true
	} else if o.CAFile != "" {
		pem, err := os.ReadFile(o.CAFile)
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no certificates in %s", o.CAFile)
		}
		tlsCfg.RootCAs = pool
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tlsCfg
	return &Client{
		base: strings.TrimRight(o.URL, "/") + "/api2/json",
		auth: "PVEAPIToken=" + o.TokenID + "=" + o.TokenSecret,
		hc:   &http.Client{Transport: tr, Timeout: 60 * time.Second},
	}, nil
}

// APIError is a non-2xx answer from Proxmox.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return fmt.Sprintf("proxmox: HTTP %d: %s", e.Status, e.Message) }

// IsNotFound reports whether err says the guest does not exist.
func IsNotFound(err error) bool {
	var ae *APIError
	if !errors.As(err, &ae) {
		return false
	}
	m := strings.ToLower(ae.Message)
	return ae.Status == 404 || strings.Contains(m, "does not exist") || strings.Contains(m, "no such")
}

func (c *Client) do(ctx context.Context, method, path string, params url.Values, out any) error {
	u := c.base + path
	var body io.Reader
	if method == http.MethodGet || method == http.MethodDelete {
		if len(params) > 0 {
			u += "?" + params.Encode()
		}
	} else if params != nil {
		body = strings.NewReader(params.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", c.auth)
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		msg := strings.TrimSpace(resp.Status)
		var env struct {
			Errors  map[string]string `json:"errors"`
			Message string            `json:"message"`
		}
		if json.Unmarshal(raw, &env) == nil {
			if env.Message != "" {
				msg = env.Message
			}
			for k, v := range env.Errors {
				msg += fmt.Sprintf("; %s: %s", k, v)
			}
		}
		// PVE often puts the real reason in the status line.
		if resp.Status != "" && !strings.Contains(msg, resp.Status) {
			msg = resp.Status + " " + msg
		}
		return &APIError{Status: resp.StatusCode, Message: strings.TrimSpace(msg)}
	}
	if out == nil {
		return nil
	}
	env := struct {
		Data json.RawMessage `json:"data"`
	}{}
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("proxmox: decode %s %s: %w", method, path, err)
	}
	if len(env.Data) == 0 || string(env.Data) == "null" {
		return nil
	}
	return json.Unmarshal(env.Data, out)
}

func lxcPath(node string, vmid int, rest string) string {
	return fmt.Sprintf("/nodes/%s/lxc/%d%s", url.PathEscape(node), vmid, rest)
}

// FlexInt decodes PVE numbers and booleans that may arrive as 1, "1", true or "".
type FlexInt int64

func (f *FlexInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	switch s {
	case "", "null", "false":
		*f = 0
		return nil
	case "true":
		*f = 1
		return nil
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fmt.Errorf("proxmox: not a number: %s", b)
	}
	*f = FlexInt(n)
	return nil
}

// Resource is an entry of /cluster/resources?type=vm.
type Resource struct {
	VMID     int     `json:"-"`
	RawVMID  FlexInt `json:"vmid"`
	Name     string  `json:"name"`
	Node     string  `json:"node"`
	Type     string  `json:"type"` // lxc | qemu
	Status   string  `json:"status"`
	Tags     string  `json:"tags"`
	Template FlexInt `json:"template"`
	Uptime   FlexInt `json:"uptime"`
	Lock     string  `json:"lock"`
}

func (r Resource) HasTag(tag string) bool {
	for _, t := range strings.FieldsFunc(r.Tags, func(c rune) bool { return c == ';' || c == ',' || c == ' ' }) {
		if t == tag {
			return true
		}
	}
	return false
}

func (c *Client) ClusterGuests(ctx context.Context) ([]Resource, error) {
	var out []Resource
	err := c.do(ctx, http.MethodGet, "/cluster/resources", url.Values{"type": {"vm"}}, &out)
	for i := range out {
		out[i].VMID = int(out[i].RawVMID)
	}
	return out, err
}

func (c *Client) NextID(ctx context.Context) (int, error) {
	var s json.RawMessage
	if err := c.do(ctx, http.MethodGet, "/cluster/nextid", nil, &s); err != nil {
		return 0, err
	}
	str := strings.Trim(string(s), `"`)
	return strconv.Atoi(str)
}

// CloneLXC clones template vmid into newid and returns the task UPID.
func (c *Client) CloneLXC(ctx context.Context, node string, vmid, newid int, p url.Values) (string, error) {
	if p == nil {
		p = url.Values{}
	}
	p.Set("newid", strconv.Itoa(newid))
	var upid string
	err := c.do(ctx, http.MethodPost, lxcPath(node, vmid, "/clone"), p, &upid)
	return upid, err
}

// SetLXCConfig updates the container config (synchronous for LXC).
func (c *Client) SetLXCConfig(ctx context.Context, node string, vmid int, p url.Values) error {
	return c.do(ctx, http.MethodPut, lxcPath(node, vmid, "/config"), p, nil)
}

func (c *Client) LXCConfig(ctx context.Context, node string, vmid int) (map[string]any, error) {
	var out map[string]any
	err := c.do(ctx, http.MethodGet, lxcPath(node, vmid, "/config"), nil, &out)
	return out, err
}

// ResizeLXC grows a disk. Returns a UPID (may be empty on old PVE versions).
func (c *Client) ResizeLXC(ctx context.Context, node string, vmid int, disk, size string) (string, error) {
	var upid string
	err := c.do(ctx, http.MethodPut, lxcPath(node, vmid, "/resize"), url.Values{"disk": {disk}, "size": {size}}, &upid)
	return upid, err
}

func (c *Client) StartLXC(ctx context.Context, node string, vmid int) (string, error) {
	var upid string
	err := c.do(ctx, http.MethodPost, lxcPath(node, vmid, "/status/start"), url.Values{}, &upid)
	return upid, err
}

// StopLXC hard-stops a container.
func (c *Client) StopLXC(ctx context.Context, node string, vmid int) (string, error) {
	var upid string
	err := c.do(ctx, http.MethodPost, lxcPath(node, vmid, "/status/stop"), url.Values{}, &upid)
	return upid, err
}

// DeleteLXC destroys a stopped container.
func (c *Client) DeleteLXC(ctx context.Context, node string, vmid int) (string, error) {
	var upid string
	err := c.do(ctx, http.MethodDelete, lxcPath(node, vmid, ""),
		url.Values{"purge": {"1"}, "destroy-unreferenced-disks": {"1"}}, &upid)
	return upid, err
}

// Version returns the PVE version, e.g. "8.4.1".
func (c *Client) Version(ctx context.Context) (string, error) {
	var v struct {
		Version string `json:"version"`
	}
	err := c.do(ctx, http.MethodGet, "/version", nil, &v)
	return v.Version, err
}

// ParseSize converts PVE sizes like "8G" or "512M" to bytes.
func ParseSize(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	mult := int64(1)
	switch s[len(s)-1] {
	case 'K':
		mult = 1 << 10
	case 'M':
		mult = 1 << 20
	case 'G':
		mult = 1 << 30
	case 'T':
		mult = 1 << 40
	}
	if mult != 1 {
		s = s[:len(s)-1]
	} // like PVE's parse_size, a bare number means bytes
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return int64(f * float64(mult)), true
}

// DiskSize extracts size= from a PVE disk option string such as "local-lvm:vm-1-disk-0,size=8G".
func DiskSize(opt string) (int64, bool) {
	for _, part := range strings.Split(opt, ",") {
		if v, ok := strings.CutPrefix(part, "size="); ok {
			return ParseSize(v)
		}
	}
	return 0, false
}

type LXCStatus struct {
	Status   string  `json:"status"`
	Name     string  `json:"name"`
	Lock     string  `json:"lock"`
	Uptime   FlexInt `json:"uptime"`
	Template FlexInt `json:"template"`
}

func (c *Client) LXCStatusCurrent(ctx context.Context, node string, vmid int) (*LXCStatus, error) {
	var s LXCStatus
	if err := c.do(ctx, http.MethodGet, lxcPath(node, vmid, "/status/current"), nil, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// Interface is an entry of /nodes/{node}/lxc/{vmid}/interfaces.
type Interface struct {
	Name        string `json:"name"`
	HWAddr      string `json:"hwaddr"`
	Inet        string `json:"inet"`  // "10.0.0.5/24"
	Inet6       string `json:"inet6"` // "fe80::1/64"
	IPAddresses []struct {
		Address string  `json:"ip-address"`
		Type    string  `json:"ip-address-type"`
		Prefix  FlexInt `json:"prefix"` // a string on some PVE versions
	} `json:"ip-addresses"`
}

// LXCAddresses returns the non-loopback IP addresses of a running container.
func (c *Client) LXCAddresses(ctx context.Context, node string, vmid int) ([]string, error) {
	var ifs []Interface
	if err := c.do(ctx, http.MethodGet, lxcPath(node, vmid, "/interfaces"), nil, &ifs); err != nil {
		return nil, err
	}
	var out []string
	add := func(a string) {
		if a == "" {
			return
		}
		if i := strings.IndexByte(a, '/'); i >= 0 {
			a = a[:i]
		}
		out = append(out, a)
	}
	for _, i := range ifs {
		if i.Name == "lo" {
			continue
		}
		add(i.Inet)
		add(i.Inet6)
		for _, a := range i.IPAddresses {
			add(a.Address)
		}
	}
	return out, nil
}

type TaskStatus struct {
	Status     string `json:"status"` // running | stopped
	ExitStatus string `json:"exitstatus"`
}

// NodeFromUPID extracts the node name from a UPID ("UPID:node:...").
func NodeFromUPID(upid string) string {
	parts := strings.Split(upid, ":")
	if len(parts) > 2 && parts[0] == "UPID" {
		return parts[1]
	}
	return ""
}

// WaitTask blocks until the task finishes and returns an error unless it ended OK.
func (c *Client) WaitTask(ctx context.Context, upid string) error {
	if upid == "" {
		return nil
	}
	node := NodeFromUPID(upid)
	if node == "" {
		return fmt.Errorf("proxmox: malformed UPID %q", upid)
	}
	path := fmt.Sprintf("/nodes/%s/tasks/%s/status", url.PathEscape(node), url.PathEscape(upid))
	delay := 500 * time.Millisecond
	for {
		var ts TaskStatus
		if err := c.do(ctx, http.MethodGet, path, nil, &ts); err != nil {
			return err
		}
		if ts.Status == "stopped" {
			// "OK" or "WARNINGS: n" both mean success.
			if ts.ExitStatus == "OK" || strings.HasPrefix(ts.ExitStatus, "WARNINGS") {
				return nil
			}
			return fmt.Errorf("proxmox task %s failed: %s", upid, ts.ExitStatus)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		if delay < 3*time.Second {
			delay += 250 * time.Millisecond
		}
	}
}
