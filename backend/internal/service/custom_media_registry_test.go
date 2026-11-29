//go:build unit

package service

import (
	"maps"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/stretchr/testify/require"
)

func unregisterMediaProvider(platform string) {
	platform = strings.TrimSpace(platform)
	if platform == "" {
		return
	}
	mediaRegistryWriteMu.Lock()
	defer mediaRegistryWriteMu.Unlock()
	prev := currentMediaRegistry()
	if _, exists := prev.providers[platform]; !exists {
		return
	}
	nextProviders := make(map[string]MediaProvider, len(prev.providers))
	maps.Copy(nextProviders, prev.providers)
	delete(nextProviders, platform)
	nextOrder := make([]string, 0, len(prev.order))
	for _, id := range prev.order {
		if id != platform {
			nextOrder = append(nextOrder, id)
		}
	}
	mediaRegistrySnap.Store(&mediaRegistrySnapshot{
		providers: nextProviders,
		order:     nextOrder,
	})
}

type stubMediaProvider struct {
	platform string
	category domain.PlatformCategory
	prefix   string
}

func (s *stubMediaProvider) Platform() string                  { return s.platform }
func (s *stubMediaProvider) Category() domain.PlatformCategory { return s.category }
func (s *stubMediaProvider) DefaultBaseURL() string            { return "https://example.com" }
func (s *stubMediaProvider) DefaultModels() []string           { return []string{s.prefix + "v1"} }
func (s *stubMediaProvider) SupportsEndpoint(ep MediaEndpoint) bool {
	return ep == MediaEndpointImagesGenerations
}
func (s *stubMediaProvider) MatchModelPrefix(model string) bool {
	return len(model) >= len(s.prefix) && model[:len(s.prefix)] == s.prefix
}
func (s *stubMediaProvider) PrefersUpstreamURL() bool { return true }
func (s *stubMediaProvider) ParseRequestMeta(string, []byte) (*MediaRequestMeta, error) {
	return &MediaRequestMeta{Model: s.prefix + "v1"}, nil
}

func TestCustomMediaRegistryLookupAndIsolation(t *testing.T) {
	require.Equal(t, domain.PlatformCategoryText, domain.PlatformCategoryOf(PlatformOpenAI))
	require.Equal(t, domain.PlatformCategoryImage, domain.PlatformCategoryOf(PlatformSeedream))
	require.True(t, domain.IsMediaPlatform(PlatformSeedream))
	require.False(t, domain.UsesOpenAIGateway(PlatformSeedream))
	require.Contains(t, domain.PlatformIDsByCategory(domain.PlatformCategoryImage), PlatformSeedream)
	require.NotContains(t, domain.PlatformIDsByCategory(domain.PlatformCategoryText), PlatformSeedream)

	stub := &stubMediaProvider{platform: "test_video_stub", category: domain.PlatformCategoryVideo, prefix: "testvid-"}
	RegisterMediaProvider(stub)
	t.Cleanup(func() {
		unregisterMediaProvider(stub.platform)
	})

	got, ok := LookupMediaProvider("test_video_stub")
	require.True(t, ok)
	require.Equal(t, domain.PlatformCategoryVideo, got.Category())

	detected, ok := DetectMediaPlatformByModel("testvid-pro")
	require.True(t, ok)
	require.Equal(t, "test_video_stub", detected)

	detectedViaComposite, ok := DetectModelPlatform("testvid-pro")
	require.True(t, ok)
	require.Equal(t, "test_video_stub", detectedViaComposite)
}
