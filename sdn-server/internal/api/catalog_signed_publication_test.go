package api

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"

	sdnpubsub "github.com/spacedatanetwork/sdn-server/internal/pubsub"
)

// signedCatalogLoopback delivers the production signed announcement bytes to
// a consumer over HTTP. All identities and servers belong to this test.
type signedCatalogLoopback struct {
	url           string
	announcements [][]byte
}

func (p *signedCatalogLoopback) PublishDatasetUpdatePNM(ctx context.Context, ann sdnpubsub.DatasetUpdateAnnouncement) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url, bytes.NewReader(ann.PNM))
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("consumer rejected publication: %s", body)
	}
	p.announcements = append(p.announcements, bytes.Clone(ann.PNM))
	return nil
}
