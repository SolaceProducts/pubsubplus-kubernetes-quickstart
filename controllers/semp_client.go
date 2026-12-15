/*
Copyright 2023 Solace Corporation

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Minimal SEMPv2 client shared by the controllers that manage broker config

package controllers

import (
	"crypto/tls"
	"net/http"
	"time"
)

const sempRequestTimeout = 30 * time.Second

type SempClient struct {
	BaseURL    string // e.g. https://10.0.0.1:1943
	Username   string
	Password   string
	httpClient *http.Client
}

// Shared per TLS mode: a fresh http.Transport per reconcile leaks its idle connection pool.
var sempTransports = map[bool]*http.Transport{
	false: newSempTransport(false),
	true:  newSempTransport(true),
}

func newSempTransport(tlsSkipVerify bool) *http.Transport {
	return &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: tlsSkipVerify},
		// Sole ceiling: one request in flight per host and controller.
		MaxConnsPerHost: 2,
		IdleConnTimeout: 30 * time.Second,
	}
}

func NewSempClient(baseURL string, username string, password string, tlsSkipVerify bool) *SempClient {
	return &SempClient{
		BaseURL:  baseURL,
		Username: username,
		Password: password,
		httpClient: &http.Client{
			Timeout:   sempRequestTimeout,
			Transport: sempTransports[tlsSkipVerify],
		},
	}
}

type sempMeta struct {
	ResponseCode int `json:"responseCode"`
	Error        struct {
		Status      string `json:"status"`
		Description string `json:"description"`
	} `json:"error"`
}
