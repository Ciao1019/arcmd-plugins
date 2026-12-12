package main

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

// Self-hosted sync uses the existing DAV protocol with a fixed endpoint and root.
type selfHostedClient struct {
	*webdavClient
	account string
}

func (c *selfHostedClient) Name() string { return "自托管" }

func (c *selfHostedClient) TargetID(prefix string) string {
	// Never reuse deletion history across providers or accounts on the same host.
	return "selfhosted|" + c.account + "|" + c.webdavClient.TargetID(prefix)
}

func newSelfHostedClient(cfg map[string]any) (*selfHostedClient, error) {
	host := strings.ToLower(strCfg(cfg, "selfHostedDomain"))
	if !validSelfHostedDomain(host) {
		return nil, errors.New("请填写域名或域名:端口，省略 https:// 和路径")
	}
	user := strCfg(cfg, "selfHostedUsername")
	if user == "" || strings.Contains(user, ":") || strings.IndexFunc(user, unicode.IsSpace) >= 0 || strings.IndexFunc(user, unicode.IsControl) >= 0 {
		return nil, errors.New("请填写有效的自托管账号，不能包含空白或冒号")
	}
	pass, err := sdkGetSecret("selfHostedPassword")
	if err != nil {
		return nil, fmt.Errorf("读取自托管密码失败: %w", err)
	}
	if pass == "" {
		return nil, errors.New("请填写自托管密码")
	}
	// Settings and secrets are read separately. A concurrent settings change
	// must not send the new password to a previously selected server.
	current, err := sdkGetConfig()
	if err != nil {
		return nil, err
	}
	if strCfg(current, "provider") != "selfhosted" || strings.ToLower(strCfg(current, "selfHostedDomain")) != host || strCfg(current, "selfHostedUsername") != user {
		return nil, errors.New("自托管配置已更改，请重试")
	}
	dav, err := newWebDAVClient("https://"+host+"/dav/", user, pass, "ArcMD", false)
	if err != nil {
		return nil, err
	}
	return &selfHostedClient{dav, sha256HexBytes([]byte(user))}, nil
}

func validSelfHostedDomain(host string) bool {
	// Accept only a host and optional port. Reject paths, userinfo and URL escapes.
	u, err := url.Parse("https://" + host)
	if err != nil || u.Host != host || strings.HasSuffix(host, ":") || strings.Contains(host, "%") {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return false
		}
	}
	name := u.Hostname()
	if strings.HasPrefix(host, "[") {
		ip, err := netip.ParseAddr(name)
		return err == nil && ip.Is6()
	}
	if len(name) > 253 || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789-.") != "" {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
	}
	return true
}
