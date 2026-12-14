package panel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-resty/resty/v2"
	"github.com/sirupsen/logrus"
	"github.com/ssw-cloud/v2naive/internal/conf"
	"github.com/vmihailenco/msgpack/v5"
)

const (
	DefaultCertFile = "/etc/v2naive/fullchain.cer"
	DefaultKeyFile  = "/etc/v2naive/cert.key"
)

type Client struct {
	client           *resty.Client
	APIHost          string
	Token            string
	NodeID           int
	nodeEtag         string
	userEtag         string
	responseBodyHash string
}

type NodeInfo struct {
	Id           int
	Tag          string
	Protocol     string
	Host           string               `json:"host"`
	ListenIP       string               `json:"listen_ip"`
	ServerPort     int                  `json:"server_port"`
	SpeedLimit     int                  `json:"speed_limit"`
	AutoSpeedLimit AutoSpeedLimitConfig `json:"auto_speed_limit"`
	TLS            int                  `json:"tls"`
	TLSSettings  TlsSettings `json:"tls_settings"`
	BaseConfig   BaseConfig  `json:"base_config"`
	CertInfo     *CertInfo
	PushInterval time.Duration
	PullInterval time.Duration
}

type BaseConfig struct {
	PushInterval           int `json:"push_interval"`
	PullInterval           int `json:"pull_interval"`
	DeviceOnlineMinTraffic int `json:"device_online_min_traffic"`
	NodeReportMinTraffic   int `json:"node_report_min_traffic"`
}

type AutoSpeedLimitConfig struct {
	TrafficGB  float64 `json:"traffic_gb"`
	SpeedLimit int     `json:"speed_limit"`
}

func (c AutoSpeedLimitConfig) ThresholdBytes() int64 {
	if c.TrafficGB <= 0 {
		return 0
	}
	return int64(math.Round(c.TrafficGB * 1024 * 1024 * 1024))
}

func (c AutoSpeedLimitConfig) Enabled() bool {
	return c.ThresholdBytes() > 0 && c.SpeedLimit > 0
}

type TlsSettings struct {
	ServerName       string   `json:"server_name"`
	ServerNames      []string `json:"server_names"`
	CertMode         string   `json:"cert_mode"`
	CertFile         string   `json:"cert_file"`
	KeyFile          string   `json:"key_file"`
	Provider         string   `json:"provider"`
	DNSEnv           string   `json:"dns_env"`
	RejectUnknownSni int      `json:"reject_unknown_sni"`
	AllowInsecure    int      `json:"allow_insecure"`
}

func (t *TlsSettings) UnmarshalJSON(data []byte) error {
	type rawTLSSettings struct {
		ServerName       string          `json:"server_name"`
		ServerNames      []string        `json:"server_names"`
		CertMode         string          `json:"cert_mode"`
		CertFile         string          `json:"cert_file"`
		KeyFile          string          `json:"key_file"`
		Provider         string          `json:"provider"`
		DNSEnv           string          `json:"dns_env"`
		RejectUnknownSni json.RawMessage `json:"reject_unknown_sni"`
		AllowInsecure    json.RawMessage `json:"allow_insecure"`
	}

	var raw rawTLSSettings
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}

	t.ServerName = raw.ServerName
	t.ServerNames = raw.ServerNames
	t.CertMode = raw.CertMode
	t.CertFile = raw.CertFile
	t.KeyFile = raw.KeyFile
	t.Provider = raw.Provider
	t.DNSEnv = raw.DNSEnv
	t.RejectUnknownSni = parseFlexibleInt(raw.RejectUnknownSni)
	t.AllowInsecure = parseFlexibleInt(raw.AllowInsecure)
	return nil
}

func parseFlexibleInt(data json.RawMessage) int {
	if len(data) == 0 || string(data) == "null" {
		return 0
	}

	var intValue int
	if err := json.Unmarshal(data, &intValue); err == nil {
		return intValue
	}

	var boolValue bool
	if err := json.Unmarshal(data, &boolValue); err == nil {
		if boolValue {
			return 1
		}
		return 0
	}

	var stringValue string
	if err := json.Unmarshal(data, &stringValue); err == nil {
		switch strings.ToLower(strings.TrimSpace(stringValue)) {
		case "1", "true", "yes", "on":
			return 1
		default:
			return 0
		}
	}

	return 0
}

type CertInfo struct {
	CertMode         string
	CertFile         string
	KeyFile          string
	Email            string
	CertDomain       string
	DNSEnv           map[string]string
	Provider         string
	RejectUnknownSni bool
}

type UserInfo struct {
	Id          int    `json:"id" msgpack:"id"`
	Uuid        string `json:"uuid" msgpack:"uuid"`
	SpeedLimit  int    `json:"speed_limit" msgpack:"speed_limit"`
	DeviceLimit int    `json:"device_limit" msgpack:"device_limit"`
}

type UserListBody struct {
	Users []UserInfo `json:"users" msgpack:"users"`
}

type AliveMap struct {
	Alive map[int]int `json:"alive"`
}

type UserTraffic struct {
	UID      int
	Upload   int64
	Download int64
	UUID     string `json:"-"`
}

type OnlineUser struct {
	UID int
	IP  string
}

func New(c *conf.NodeConfig) (*Client, error) {
	client := resty.New()
	retryCount := conf.DefaultNodeRetryCount
	if c.RetryCount != nil {
		retryCount = *c.RetryCount
	}
	client.SetRetryCount(retryCount)
	client.SetHeader("User-Agent", fmt.Sprintf("v2naive go-resty/%s", resty.Version))
	if c.Timeout > 0 {
		client.SetTimeout(time.Duration(c.Timeout) * time.Second)
	} else {
		client.SetTimeout(time.Duration(conf.DefaultNodeTimeout) * time.Second)
	}
	client.OnError(func(req *resty.Request, err error) {
		var respErr *resty.ResponseError
		if errors.As(err, &respErr) {
			logrus.Error(respErr.Err)
		}
	})
	client.SetBaseURL(c.APIHost)
	client.SetQueryParams(map[string]string{
		"node_type": "v2node",
		"node_id":   strconv.Itoa(c.NodeID),
		"token":     c.Key,
	})
	return &Client{
		client:  client,
		Token:   c.Key,
		APIHost: c.APIHost,
		NodeID:  c.NodeID,
	}, nil
}

func (c *Client) GetNodeInfo(ctx context.Context) (*NodeInfo, error) {
	const path = "/api/v2/server/config"
	resp, err := c.client.R().
		SetContext(ctx).
		SetHeader("If-None-Match", c.nodeEtag).
		ForceContentType("application/json").
		Get(path)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, fmt.Errorf("received nil response")
	}
	if resp.StatusCode() == 304 {
		return nil, nil
	}
	if err := checkResponseStatus(resp); err != nil {
		return nil, err
	}

	hash := sha256.Sum256(resp.Body())
	newBodyHash := hex.EncodeToString(hash[:])
	if c.responseBodyHash == newBodyHash {
		return nil, nil
	}
	c.responseBodyHash = newBodyHash
	c.nodeEtag = strings.Trim(resp.Header().Get("ETag"), "\"")

	var cfg NodeInfo
	if err := json.Unmarshal(resp.Body(), &cfg); err != nil {
		return nil, fmt.Errorf("decode node params error: %w", err)
	}
	if err := cfg.Normalize(c.NodeID, c.APIHost); err != nil {
		return nil, err
	}

	return &cfg, nil
}

func (cfg *NodeInfo) Normalize(nodeID int, apiHost string) error {
	if cfg.Protocol != "naive" {
		return fmt.Errorf("unsupported protocol: %s", cfg.Protocol)
	}
	cfg.Id = nodeID
	cfg.Tag = fmt.Sprintf("[%s]-naive:%d", apiHost, nodeID)
	if cfg.BaseConfig.PushInterval > 0 {
		cfg.PushInterval = time.Duration(cfg.BaseConfig.PushInterval) * time.Second
	} else if cfg.PushInterval <= 0 {
		cfg.PushInterval = time.Minute
	}
	if cfg.BaseConfig.PullInterval > 0 {
		cfg.PullInterval = time.Duration(cfg.BaseConfig.PullInterval) * time.Second
	} else if cfg.PullInterval <= 0 {
		cfg.PullInterval = time.Minute
	}
	if cfg.SpeedLimit < 0 {
		cfg.SpeedLimit = 0
	}
	if cfg.AutoSpeedLimit.TrafficGB < 0 {
		cfg.AutoSpeedLimit.TrafficGB = 0
	}
	if cfg.AutoSpeedLimit.SpeedLimit < 0 {
		cfg.AutoSpeedLimit.SpeedLimit = 0
	}
	cfg.CertInfo = cfg.buildCertInfo()
	return nil
}

func (cfg *NodeInfo) buildCertInfo() *CertInfo {
	certFile := cfg.TLSSettings.CertFile
	keyFile := cfg.TLSSettings.KeyFile
	if certFile == "" {
		certFile = DefaultCertFile
	}
	if keyFile == "" {
		keyFile = DefaultKeyFile
	}
	dnsEnv := map[string]string{}
	if cfg.TLSSettings.DNSEnv != "" {
		pairs := strings.Split(cfg.TLSSettings.DNSEnv, ",")
		for _, pair := range pairs {
			kv := strings.SplitN(pair, "=", 2)
			if len(kv) == 2 {
				dnsEnv[kv[0]] = kv[1]
			}
		}
	}
	certDomain := cfg.TLSSettings.PrimaryServerName()
	if certDomain == "" {
		certDomain = cfg.Host
	}
	return &CertInfo{
		CertMode:         cfg.TLSSettings.CertMode,
		CertFile:         certFile,
		KeyFile:          keyFile,
		Email:            "node@v2board.com",
		CertDomain:       certDomain,
		DNSEnv:           dnsEnv,
		Provider:         cfg.TLSSettings.Provider,
		RejectUnknownSni: cfg.TLSSettings.RejectUnknownSni == 1,
	}
}

func (t TlsSettings) EffectiveServerNames() []string {
	if len(t.ServerNames) > 0 {
		return t.ServerNames
	}
	if t.ServerName == "" {
		return nil
	}
	return []string{t.ServerName}
}

func (t TlsSettings) PrimaryServerName() string {
	names := t.EffectiveServerNames()
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

func (c *Client) GetUserList(ctx context.Context) ([]UserInfo, error) {
	const path = "/api/v1/server/UniProxy/user"
	resp, err := c.client.R().
		SetContext(ctx).
		SetHeader("If-None-Match", c.userEtag).
		SetHeader("X-Response-Format", "msgpack").
		SetDoNotParseResponse(true).
		Get(path)
	if err != nil {
		return nil, err
	}
	if resp == nil || resp.RawResponse == nil {
		return nil, fmt.Errorf("received nil response or raw response")
	}
	defer resp.RawResponse.Body.Close()

	if resp.StatusCode() == 304 {
		return nil, nil
	}
	if err := checkResponseStatus(resp); err != nil {
		return nil, err
	}

	userList := &UserListBody{}
	if strings.Contains(resp.Header().Get("Content-Type"), "application/x-msgpack") {
		if err := msgpack.NewDecoder(resp.RawResponse.Body).Decode(userList); err != nil {
			return nil, fmt.Errorf("decode user list error: %w", err)
		}
	} else if err := json.NewDecoder(resp.RawResponse.Body).Decode(userList); err != nil {
		return nil, fmt.Errorf("decode user list error: %w", err)
	}
	c.userEtag = resp.Header().Get("ETag")
	return userList.Users, nil
}

func (c *Client) GetUserAlive(ctx context.Context) (map[int]int, error) {
	const path = "/api/v1/server/UniProxy/alivelist"
	resp, err := c.client.R().
		SetContext(ctx).
		ForceContentType("application/json").
		Get(path)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return map[int]int{}, nil
	}
	if resp == nil || resp.RawResponse == nil || resp.StatusCode() >= 399 {
		return map[int]int{}, nil
	}
	defer resp.RawResponse.Body.Close()

	alive := &AliveMap{}
	if err := json.Unmarshal(resp.Body(), alive); err != nil {
		return map[int]int{}, nil
	}
	if alive.Alive == nil {
		return map[int]int{}, nil
	}
	return alive.Alive, nil
}

func (c *Client) ReportUserTraffic(ctx context.Context, userTraffic []UserTraffic) error {
	data := make(map[int][]int64, len(userTraffic))
	for _, traffic := range userTraffic {
		current := data[traffic.UID]
		if len(current) == 0 {
			current = []int64{0, 0}
		}
		current[0] += traffic.Upload
		current[1] += traffic.Download
		data[traffic.UID] = current
	}
	const path = "/api/v1/server/UniProxy/push"
	resp, err := c.client.R().
		SetContext(ctx).
		SetBody(data).
		ForceContentType("application/json").
		Post(path)
	if err != nil {
		return err
	}
	return checkResponseStatus(resp)
}

func (c *Client) ReportNodeOnlineUsers(ctx context.Context, data map[int][]string) error {
	const path = "/api/v1/server/UniProxy/alive"
	resp, err := c.client.R().
		SetContext(ctx).
		SetBody(data).
		ForceContentType("application/json").
		Post(path)
	if err != nil {
		return err
	}
	return checkResponseStatus(resp)
}

func checkResponseStatus(resp *resty.Response) error {
	if resp == nil {
		return fmt.Errorf("received nil response")
	}
	if resp.StatusCode() < 400 {
		return nil
	}
	return &StatusError{
		StatusCode: resp.StatusCode(),
		Body:       shortResponseBody(resp.Body()),
	}
}

type StatusError struct {
	StatusCode int
	Body       string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("panel request failed: status=%d body=%s", e.StatusCode, e.Body)
}

func IsAuthStatusError(err error) bool {
	var statusErr *StatusError
	return errors.As(err, &statusErr) && (statusErr.StatusCode == http.StatusUnauthorized || statusErr.StatusCode == http.StatusForbidden)
}

func shortResponseBody(body []byte) string {
	text := strings.TrimSpace(string(body))
	if len(text) > 256 {
		return text[:256]
	}
	return text
}
