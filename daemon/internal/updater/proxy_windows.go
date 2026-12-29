package updater

import (
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/http/httpproxy"
	"golang.org/x/sys/windows/registry"
)

func systemClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 20 * time.Second
	tr.Proxy = func(req *http.Request) (*url.URL, error) {
		// An explicit environment proxy wins, including its NO_PROXY exclusions.
		proxy, err := http.ProxyFromEnvironment(req)
		if err != nil || proxy != nil {
			return proxy, err
		}
		env := httpproxy.FromEnvironment()
		if env.HTTPSProxy != "" {
			return nil, nil
		}
		if env.NoProxy != "" {
			env.HTTPSProxy = "http://proxy.invalid"
			if p, _ := env.ProxyFunc()(req.URL); p == nil {
				return nil, nil
			}
		}
		k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Internet Settings`, registry.QUERY_VALUE)
		if err != nil {
			return nil, nil
		}
		defer k.Close()
		enabled, _, err := k.GetIntegerValue("ProxyEnable")
		if err != nil || enabled != 1 {
			return nil, nil
		}
		server, _, _ := k.GetStringValue("ProxyServer")
		bypass, _, _ := k.GetStringValue("ProxyOverride")
		return windowsProxy(req.URL, server, bypass)
	}
	return &http.Client{Transport: tr}
}

func windowsProxy(target *url.URL, server, bypass string) (*url.URL, error) {
	host := strings.ToLower(target.Hostname())
	port := target.Port()
	if port == "" {
		port = "443"
	}
	for _, rule := range strings.Split(strings.ToLower(bypass), ";") {
		rule = strings.TrimSpace(rule)
		if rule == "<local>" && !strings.ContainsAny(host, ".:") {
			return nil, nil
		}
		if scheme, rest, ok := strings.Cut(rule, "://"); ok {
			if scheme != target.Scheme {
				continue
			}
			rule = rest
		}
		if match, _ := path.Match(rule, host); match {
			return nil, nil
		}
		if match, _ := path.Match(rule, net.JoinHostPort(host, port)); match {
			return nil, nil
		}
	}
	var selected string
	for _, entry := range strings.Split(server, ";") {
		key, value, perScheme := strings.Cut(strings.TrimSpace(entry), "=")
		if !perScheme && selected == "" {
			selected = key
		}
		if perScheme && strings.EqualFold(strings.TrimSpace(key), target.Scheme) {
			selected = strings.TrimSpace(value)
			break
		}
	}
	if selected == "" {
		return nil, nil
	}
	if !strings.Contains(selected, "://") {
		selected = "http://" + selected
	}
	u, err := url.Parse(selected)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5") {
		return nil, errDownload
	}
	if u.Port() != "" {
		if n, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || n == 0 {
			return nil, errDownload
		}
	}
	return u, nil
}
