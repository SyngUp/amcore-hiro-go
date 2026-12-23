package amcore

import (
	"github.com/SyngUp/amcore-hiro-go/cloudlibrary"
)

// CloudLibrary returns a cloudlibrary.Client bound to a snapshot of this Client's
// StoreClient and StoreSession. The blobstore HTTP client clones c.http with
// Timeout cleared (relying on caller context deadlines) so large lossless uploads
// do not hit the 30s Store/API timeout.
func (c *Client) CloudLibrary(opts ...cloudlibrary.Option) (*cloudlibrary.Client, error) {
	if c == nil {
		return nil, cloudlibrary.ErrInvalidRequest
	}
	all := make([]cloudlibrary.Option, 0, len(opts)+1)
	if c.http != nil {
		uploadHTTP := *c.http
		uploadHTTP.Timeout = 0
		all = append(all, cloudlibrary.WithHTTPClient(&uploadHTTP))
	}
	all = append(all, opts...)
	var store cloudlibrary.StoreRequester
	if c.store != nil {
		store = c.store
	}
	return cloudlibrary.NewClient(store, c.Session(), all...)
}
