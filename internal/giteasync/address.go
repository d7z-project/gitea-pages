// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package giteasync

import (
	"errors"
	"math/big"
	"strings"
)

const (
	ownerAlphabet       = "-._0123456789abcdefghijklmnopqrstuvwxyz"
	ownerDirectAlphabet = "0123456789abcdefghijklmnopqrstuvwxyz-"
)

// DefaultSiteRoute returns the host and decoded mount prefix used for matching requests.
func DefaultSiteRoute(site Site, rootHost string) (host, mount string, ok bool) {
	label, err := encodeOwnerDNSLabel(strings.ToLower(site.OwnerName))
	if err != nil || rootHost == "" || site.RepoName == "" {
		return "", "", false
	}
	host = label + "." + rootHost
	if !strings.EqualFold(site.RepoName, ".pages") {
		mount = "/" + strings.ToLower(site.RepoName)
	}
	return host, mount, len(host) <= 253
}

func encodeOwnerDNSLabel(owner string) (string, error) {
	if owner == "" || len(owner) > 40 {
		return "", errors.New("invalid owner")
	}
	direct := !strings.HasPrefix(owner, "x-") && owner[0] != '-' && owner[len(owner)-1] != '-'
	for i := 0; i < len(owner); i++ {
		c := owner[i]
		if strings.IndexByte(ownerAlphabet, c) < 0 {
			return "", errors.New("invalid owner")
		}
		if strings.IndexByte(ownerDirectAlphabet, c) < 0 {
			direct = false
		}
	}
	if direct {
		return owner, nil
	}
	number := new(big.Int)
	forty := big.NewInt(40)
	for i := 0; i < len(owner); i++ {
		number.Mul(number, forty)
		number.Add(number, big.NewInt(int64(strings.IndexByte(ownerAlphabet, owner[i])+1)))
	}
	return "x-" + number.Text(36), nil
}
