// Package cloudlibrary implements Apple Music's pure-Go iCloud Music Library
// track upload protocol (cloudLibrary/enable, UCGovernor, updateLibrary,
// SGCourier, AWS SigV4 presigned blobstore PUT) and MZDaap cloud catalog
// synchronization (login, update, items, mebs metadata edit, and mebr bulk delete).
//
// It relies solely on Go's standard library and root amcore-hiro-go packages
// (CGO_ENABLED=0, zero native fingerprint or transcoding dependencies).
package cloudlibrary
