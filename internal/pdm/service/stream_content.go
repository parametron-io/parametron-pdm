package service

import (
	"context"

	"parametron/internal/pdm/gitstore"
)

// classifyObject streams one stored object and returns its binary/text
// classification, exact size, and SHA-256 without reading the whole content
// into memory.
func (s *Service) classifyObject(ctx context.Context, digest string) (gitstore.ContentStreamInfo, error) {
	reader, err := s.objects.Open(ctx, digest)
	if err != nil {
		return gitstore.ContentStreamInfo{}, err
	}
	defer reader.Close()
	return gitstore.ClassifyContentStream(ctx, reader)
}
