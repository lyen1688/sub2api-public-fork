//go:build unit

package routes

import (
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestSeedreamCompositeEndpointRoutingAndIsolation(t *testing.T) {
	require.Equal(t, service.CompositeRouteEndpointImages, compositeRouteEndpointForPath("/v1/images/generations"))
	require.Equal(t, service.CompositeRouteEndpointImages, compositeRouteEndpointForPath("/api/v3/images/generations"))
	require.Equal(t, service.CompositeRouteEndpointImages, compositeRouteEndpointForPath("/v3/images/generations"))

	require.True(t, domain.IsMediaPlatform(service.PlatformSeedream))
	require.False(t, domain.UsesOpenAIGateway(service.PlatformSeedream))
	require.Equal(t, domain.PlatformCategoryImage, domain.PlatformCategoryOf(service.PlatformSeedream))
}
