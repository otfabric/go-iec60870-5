// SPDX-License-Identifier: MIT

// Package linklane gives the stations built on package link the lanes of
// a link station's logger, which they account at their close and flush,
// without exporting them from link.
package linklane

import "github.com/otfabric/go-iec60870-5/internal/lane"

// Of returns the lanes of the logger of a *link.Primary, *link.Secondary
// or *link.Balanced; nil for anything else, or for one without a logger.
// Package link sets it.
var Of = func(any) []*lane.Lane { return nil }
