// SPDX-License-Identifier: Apache-2.0

// Package icinga2 provides the HTTP client to talk to the Icinga API
package icinga2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/NETWAYS/alertmanager-icinga-bridge/internal/config"
)

const (
	icingaActionProcessCheckResultEndpoint = "/v1/actions/process-check-result/"
	icingaHostEndpoint                     = "/v1/objects/hosts/"
	icingaServiceEndpoint                  = "/v1/objects/services/"
)

var (
	ErrNotFound            = errors.New("no objects found")
	ErrNoEndpointReachable = errors.New("no Icinga endpoint reachable")
)

// Client is what we use to talk to the Icinga2 API
type Client struct {
	IcingaURL  []string
	headers    map[string]string
	httpClient *http.Client
	logger     *slog.Logger
}

func NewClient(config *config.Config, logger *slog.Logger) *Client {
	return NewClientWithOptions(
		WithIcingaBasicAuth(config.IcingaUser, config.IcingaPassword),
		WithIcingaAPIEndpoints(config.IcingaURL),
		WithIcingaLogger(logger),
		WithTransportDisableKeepAlives(config.IcingaDisableKeepAlives),
		WithTransportTLSClientConfig(config.IcingaTLSConfig),
	)
}

// NewClientWithOptions returns a [Client] instance using the builder pattern.
// the provided options affect various internal components of the result.
func NewClientWithOptions(opts ...builderOption) *Client {
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: 30 * time.Second,
	}
	client := &http.Client{
		// We could also use a context.WithTimeout for the requests
		Timeout: 10 * time.Second,
	}
	headers := map[string]string{
		HeaderAccept:      MIMETypeApplicationJSON,
		HeaderContentType: MIMETypeApplicationJSON,
	}
	icinga := &Client{
		IcingaURL: []string{},
		headers:   headers,
		logger:    slog.Default(),
	}

	for _, o := range opts {
		switch f := o.(type) {
		case clientOption:
			f.ApplyClient(client)
		case dialerOption:
			f.ApplyDialer(dialer)
		case icingaOption:
			f.ApplyIcinga(icinga)
		case transportOption:
			f.ApplyTransport(transport)
		}
	}

	transport.DialContext = dialer.DialContext
	client.Transport = transport
	icinga.httpClient = client

	return icinga
}

// Do is a small wrapper that tries the given request against all given Icinga API endpoints
func (c *Client) Do(req *http.Request, path string) (*http.Response, error) {
	var endpointErrors strings.Builder

	for k, v := range c.headers {
		req.Header.Set(k, v)
	}

	for _, base := range c.IcingaURL {
		// Since we determine what the path is this probably won't fail
		req.URL, _ = req.URL.Parse(base + path)

		// Reset the body for the attempt, http.Client.Do always drains/closes
		if req.GetBody != nil {
			body, _ := req.GetBody()
			req.Body = body
		}

		c.logger.Debug(fmt.Sprintf("Calling Icinga API at %s", req.URL), "component", "icinga")

		resp, err := c.httpClient.Do(req)

		if err != nil {
			c.logger.Warn(fmt.Sprintf("Icinga API not reachable at %s. Trying next endpoint", req.URL), "component", "icinga", "error", err.Error())
			fmt.Fprintf(&endpointErrors, " error: '%s' from '%s'", req.URL, err.Error())

			// Trying the next endpoint
			continue
		}

		if resp.StatusCode >= 500 {
			resp.Body.Close()
			fmt.Fprintf(&endpointErrors, " error: '%d' from '%s'", resp.StatusCode, req.URL)

			continue
		}

		return resp, nil
	}

	return nil, fmt.Errorf("%w: %s", ErrNoEndpointReachable, endpointErrors.String())
}

// ProcessCheckResult handles a process-check-result with a given Action
func (c *Client) ProcessCheckResult(ctx context.Context, action Action) error {
	c.logger.Debug("Processing CheckResult at Icinga API", "component", "icinga")

	data, errMarshal := json.Marshal(action)

	if errMarshal != nil {
		return fmt.Errorf("error encoding request: %w", errMarshal)
	}

	c.logger.Debug("Sending process-check-result", "component", "icinga", "data", string(data))

	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, "", bytes.NewReader(data))

	if errReq != nil {
		return errReq
	}

	res, errDo := c.Do(req, icingaActionProcessCheckResultEndpoint)

	if errDo != nil {
		return errDo
	}

	switch {
	case res.StatusCode == http.StatusNotFound:
		closeBody(res)
		return ErrNotFound
	case res.StatusCode > 299:
		return parseAPIError(res.StatusCode, res.Body)
	default:
		closeBody(res)
	}

	c.logger.Debug("Processed CheckResult at Icinga API", "component", "icinga")

	return nil
}

// GetHost returns the host that matches the given name
func (c *Client) GetHost(ctx context.Context, name string) (Host, error) {
	c.logger.Debug("Fetching host from Icinga API", "component", "icinga")

	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, "", nil)

	if errReq != nil {
		return Host{}, errReq
	}

	res, errDo := c.Do(req, icingaHostEndpoint+name)

	if errDo != nil {
		return Host{}, errDo
	}

	defer res.Body.Close()

	if res.StatusCode == http.StatusNotFound {
		return Host{}, ErrNotFound
	}

	bodyBytes, errReadBody := io.ReadAll(res.Body)

	if errReadBody != nil {
		return Host{}, fmt.Errorf("could not read HTTP body: %w", errReadBody)
	}

	result := HostResults{}

	errDecode := json.Unmarshal(bodyBytes, &result)

	if errDecode != nil {
		c.logger.Debug("Response body: " + string(bodyBytes))
		return Host{}, fmt.Errorf("could not unmarshal JSON: %w", errDecode)
	}

	if len(result.Results) < 1 {
		return Host{}, ErrNotFound
	}

	host := result.Results[0].Host

	c.logger.Debug("Fetched host from Icinga API", "component", "icinga")

	return host, nil
}

// GetService returns the service that matches the given name
func (c *Client) GetService(ctx context.Context, name string) (Service, error) {
	c.logger.Debug("Fetching service from Icinga API", "component", "icinga")

	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, "", nil)

	if errReq != nil {
		return Service{}, errReq
	}

	res, errDo := c.Do(req, icingaServiceEndpoint+name)

	if errDo != nil {
		return Service{}, errDo
	}

	defer res.Body.Close()

	if res.StatusCode == http.StatusNotFound {
		return Service{}, ErrNotFound
	}

	bodyBytes, errReadBody := io.ReadAll(res.Body)

	if errReadBody != nil {
		return Service{}, fmt.Errorf("could not read HTTP body: %w", errReadBody)
	}

	result := ServiceResults{}

	errDecode := json.Unmarshal(bodyBytes, &result)

	if errDecode != nil {
		c.logger.Debug("Response body: " + string(bodyBytes))
		return Service{}, fmt.Errorf("could not unmarshal JSON: %w", errDecode)
	}

	if len(result.Results) < 1 {
		return Service{}, ErrNotFound
	}

	service := result.Results[0].Service

	c.logger.Debug("Fetched service from Icinga API", "component", "icinga")

	return service, nil
}

// GetServices returns all services that match the given filter
func (c *Client) GetServices(ctx context.Context, filter QueryFilter) ([]Service, error) {
	c.logger.Debug("Fetching services from Icinga API", "component", "icinga")

	data, errMarshal := json.Marshal(filter)

	if errMarshal != nil {
		return []Service{}, fmt.Errorf("error encoding request: %w", errMarshal)
	}

	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, "", bytes.NewReader(data))

	if errReq != nil {
		return []Service{}, errReq
	}

	res, errDo := c.Do(req, icingaServiceEndpoint)

	if errDo != nil {
		return []Service{}, errDo
	}

	defer res.Body.Close()

	if res.StatusCode == http.StatusNotFound {
		return []Service{}, ErrNotFound
	}

	bodyBytes, errReadBody := io.ReadAll(res.Body)

	if errReadBody != nil {
		return []Service{}, fmt.Errorf("could not read HTTP body: %w", errReadBody)
	}

	result := ServiceResults{}

	errDecode := json.Unmarshal(bodyBytes, &result)

	if errDecode != nil {
		c.logger.Debug("Response body: " + string(bodyBytes))
		return []Service{}, fmt.Errorf("could not unmarshal JSON: %w", errDecode)
	}

	services := make([]Service, 0, len(result.Results))

	for _, result := range result.Results {
		services = append(services, result.Service)
	}

	c.logger.Debug("Fetched services from Icinga API", "component", "icinga")

	return services, nil
}

// CreateService creates the given service at the Icinga API
func (c *Client) CreateService(ctx context.Context, service Service) error {
	c.logger.Debug("Creating service at Icinga API", "component", "icinga")

	serviceCreate := ServiceCreate{Templates: service.Templates, Attrs: service}
	// Strip "name" from create payload
	serviceCreate.Attrs.Name = ""

	data, errMarshal := json.Marshal(serviceCreate)

	if errMarshal != nil {
		return fmt.Errorf("error encoding request: %w", errMarshal)
	}

	req, errReq := http.NewRequestWithContext(ctx, http.MethodPut, "", bytes.NewReader(data))

	if errReq != nil {
		return errReq
	}

	res, errDo := c.Do(req, icingaServiceEndpoint+service.FullName())

	if errDo != nil {
		return errDo
	}

	switch {
	case res.StatusCode > 299:
		return parseAPIError(res.StatusCode, res.Body)
	default:
		closeBody(res)
	}

	c.logger.Debug("Created service at Icinga API", "component", "icinga")

	return nil
}

// UpdateService updates the given service at the Icinga API
func (c *Client) UpdateService(ctx context.Context, service Service) error {
	c.logger.Debug("Updating service at Icinga API", "component", "icinga")

	serviceUpdate := ServiceCreate{Attrs: service}
	// Strip "name" from update payload
	serviceUpdate.Attrs.Name = ""

	data, errMarshal := json.Marshal(serviceUpdate)

	if errMarshal != nil {
		return fmt.Errorf("error encoding request: %w", errMarshal)
	}

	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, "", bytes.NewReader(data))

	if errReq != nil {
		return errReq
	}

	res, errDo := c.Do(req, icingaServiceEndpoint+service.FullName())

	if errDo != nil {
		return errDo
	}

	switch {
	case res.StatusCode > 299:
		return parseAPIError(res.StatusCode, res.Body)
	default:
		closeBody(res)
	}

	c.logger.Debug("Updated service at Icinga API", "component", "icinga")

	return nil
}

// DeleteService removes the given service at the Icinga API
func (c *Client) DeleteService(ctx context.Context, name string) error {
	c.logger.Debug("Deleting service at Icinga API", "component", "icinga")

	req, errReq := http.NewRequestWithContext(ctx, http.MethodDelete, "", nil)

	if errReq != nil {
		return errReq
	}

	u := url.URL{
		Path: icingaServiceEndpoint + name,
	}

	params := url.Values{"cascade": []string{"1"}}

	u.RawQuery = params.Encode()

	res, errDo := c.Do(req, u.String())

	if errDo != nil {
		return errDo
	}

	switch {
	case res.StatusCode > 299:
		return parseAPIError(res.StatusCode, res.Body)
	default:
		closeBody(res)
	}

	c.logger.Debug("Deleted service at Icinga API", "component", "icinga")

	return nil
}

// parseAPIError parses the data from the provided reader as API error.
// if that fails, the parsing error is returned. if the response does
// not represent an error, nil is returned. otherwise the API error(s)
// are returned, wrapped in a single error object.
func parseAPIError(code int, r io.ReadCloser) error {
	data, err := io.ReadAll(r)
	_ = r.Close()

	if err != nil {
		return fmt.Errorf("unable to read data from API response: %w", err)
	}

	result := new(OperationResults)
	switch {
	case len(data) == 0:
		result.Results = []OperationStatus{
			NewSimpleOperationStatus(code, "No error reason provided"),
		}
	case data[0] == '<':
		// occasionally the Icinga2 API responds with HTML instead of JSON
		result.Results = []OperationStatus{
			NewSimpleOperationStatus(code, string(data)),
		}
	default:
		err = json.Unmarshal(data, result)
		if err != nil {
			return fmt.Errorf("unable to parse API error response: %w", err)
		}
	}

	return result.NewError()
}

// closeBody ensures the body is read and then closed.
// Used in calls where we don't need to read the body.
func closeBody(res *http.Response) {
	//nolint: errcheck
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
}
