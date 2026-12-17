package providers

import (
	"context"
	"errors"
	"net/http"
	"regexp"

	"github.com/kkz6/launch-go/internal/modules/server/models"
	"github.com/kkz6/launch-go/internal/modules/server/types"
	"github.com/kkz6/launch-go/internal/pkg/httpclient"
)

const UnconfirmedCreateMessage = "The cloud provider may have created this server. Check the provider account. If the VM exists, connect it as a custom server. If it is absent, create a new server."

var (
	providerIDFormat        = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	errInstanceNotFound     = errors.New("provider instance no longer exists")
	errBeforeInstanceCreate = errors.New("cloud instance creation did not start")
)

func ProvisionInstanceID(server *models.Server) (string, error) {
	var key string
	switch server.Provider {
	case types.ProviderDigitalOcean:
		key = "droplet_id"
	case types.ProviderHetzner:
		key = "hetzner_id"
	case types.ProviderLinode:
		key = "linode_id"
	case types.ProviderVultr:
		key = "vultr_id"
	default:
		return "", errors.New("provider does not support cloud provisioning")
	}

	var id string
	for _, field := range []string{key, "provider_server_id"} {
		if _, present := server.ProviderData[field]; !present {
			continue
		}
		value := ExtractServerID(server.ProviderData, field)
		if !providerIDFormat.MatchString(value) || (id != "" && id != value) {
			return "", errors.New("saved cloud instance ID is invalid or inconsistent")
		}
		id = value
	}
	return id, nil
}

func IsInstanceNotFound(err error) bool { return errors.Is(err, errInstanceNotFound) }

func (p *BaseCloudProvider) provisionClient(token string, options ...httpclient.Option) *httpclient.Client {
	options = append(options, httpclient.WithAuth(token), httpclient.WithHTTPClient(&http.Client{
		Timeout:       httpclient.DefaultTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}))
	return httpclient.NewClient(p.baseURL, options...)
}

func IsDefinitiveCreateRejection(err error) bool {
	if errors.Is(err, errBeforeInstanceCreate) || errors.Is(err, ErrInvalidCredentials) {
		return true
	}
	e, ok := IsHTTPErrorUnwrap(err)
	if !ok {
		return false
	}
	switch e.StatusCode {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusUnprocessableEntity, http.StatusTooManyRequests:
		return true
	}
	return false
}

func (p *BaseCloudProvider) lookupInstance(ctx context.Context, server *models.Server, credentials map[string]any, collection, object string) (map[string]any, error) {
	token, err := ExtractToken(credentials)
	if err != nil {
		return nil, err
	}
	id, err := ProvisionInstanceID(server)
	if err != nil {
		return nil, err
	}
	if id == "" {
		return nil, errors.New("cloud instance ID is missing")
	}
	body, err := DoGet(ctx, p.NewClient(token), collection+"/"+id)
	if err != nil {
		if apiErr, ok := httpclient.IsHTTPError(err); ok && apiErr.IsNotFound() {
			return nil, errInstanceNotFound
		}
		return nil, WrapHTTPError(err, "get cloud instance")
	}
	instance := body
	if object != "" {
		instance, _ = GetNestedMap(body, object)
	}
	if ExtractServerID(instance, "id") != id {
		return nil, errors.New("provider response does not identify the requested instance")
	}
	return instance, nil
}
