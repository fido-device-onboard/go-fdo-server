// SPDX-FileCopyrightText: (C) 2024 Intel Corporation
// SPDX-License-Identifier: Apache 2.0

package to0

import (
	"context"
	"encoding/hex"
	"fmt"
	"log/slog"
	"time"

	"github.com/fido-device-onboard/go-fdo"
	"github.com/fido-device-onboard/go-fdo-server/internal/tls"
	fdohttp "github.com/fido-device-onboard/go-fdo/http"
	"github.com/fido-device-onboard/go-fdo/protocol"
)

// to0Client is the minimal interface used from the TO0 client.
type to0Client interface {
	RegisterBlob(ctx context.Context, transport fdo.Transport, guid protocol.GUID, to2Addrs []protocol.RvTO2Addr) (uint32, error)
}

// rvto2AddrState is the minimal interface for RVTO2Addr state operations.
type rvto2AddrState interface {
	Get(ctx context.Context) ([]protocol.RvTO2Addr, error)
}

// Allow test-time injection of dependencies.
var (
	newTO0Client = func(vouchers fdo.OwnerVoucherPersistentState, keys fdo.OwnerKeyPersistentState, defaultTTL uint32) to0Client {
		return &voucherVersionTO0Client{vouchers: vouchers, keys: keys, ttl: defaultTTL}
	}
	makeTransport = tls.TlsTransport
)

// voucherVersionTO0Client runs TO0 with the protocol version of the device's
// ownership voucher: 101 for FDO 1.1 devices and 200 for FDO 2.0 devices.
// The version matters beyond the URL: FDO 2.0 signs to1d with a domain
// separation tag (external_aad) and FDO 1.01 does not, so a blob registered
// with the other version would fail the device's to1d check in TO2.
type voucherVersionTO0Client struct {
	vouchers fdo.OwnerVoucherPersistentState
	keys     fdo.OwnerKeyPersistentState
	ttl      uint32
}

func (c *voucherVersionTO0Client) RegisterBlob(ctx context.Context, transport fdo.Transport, guid protocol.GUID, to2Addrs []protocol.RvTO2Addr) (uint32, error) {
	ov, err := c.vouchers.Voucher(ctx, guid)
	if err != nil {
		return 0, fmt.Errorf("error looking up voucher for guid='%s': %w", guid, err)
	}
	version := protocol.Version(ov.Version)
	if !version.IsValid() {
		return 0, fmt.Errorf("unsupported voucher protocol version %d for guid='%s'", ov.Version, guid)
	}
	t, ok := transport.(*fdohttp.Transport)
	if !ok {
		return 0, fmt.Errorf("unsupported TO0 transport %T", transport)
	}
	t.FdoVersion = version
	return (&fdo.TO0Client{
		Vouchers:  c.vouchers,
		OwnerKeys: c.keys,
		TTL:       c.ttl,
		Version:   version,
	}).RegisterBlob(ctx, t, guid, to2Addrs)
}

func RegisterRvBlob(ctx context.Context, rvInfo [][]protocol.RvInstruction, to0Guid string, voucherState fdo.OwnerVoucherPersistentState, keyState fdo.OwnerKeyPersistentState, rvto2addrState rvto2AddrState, insecureTLS bool, defaultTTL uint32) (uint32, error) { // Parse to0-guid flag
	guidBytes, err := hex.DecodeString(to0Guid)
	if err != nil {
		return 0, fmt.Errorf("error parsing hex GUID of device to register RV blob: %w", err)
	}
	if len(guidBytes) != 16 {
		return 0, fmt.Errorf("error parsing hex GUID of device to register RV blob: must be 16 bytes")
	}
	var guid protocol.GUID
	copy(guid[:], guidBytes)

	// Retrieve owner TO2 address info from state
	to2Addrs, err := rvto2addrState.Get(ctx)
	if err != nil {
		return 0, fmt.Errorf("error fetching RVTO2Addr: %w", err)
	}
	if len(to2Addrs) == 0 {
		return 0, fmt.Errorf("no RVTO2Addr configuration found - please set it using the management API")
	}

	ownerRvInfo := protocol.ParseOwnerRvInfo(rvInfo)
	if len(ownerRvInfo) == 0 {
		return 0, fmt.Errorf("no RV info found that is usable for the owner")
	}

	// TODO: This bypass handling should be moved to protocol.ParseOwnerRvInfo() in go-fdo library.
	// Per FIDO 1.1 spec Table 3.6, RVBypass applies to Device only and shouldn't be returned
	// as a directive to the Owner server. See: https://github.com/fido-device-onboard/go-fdo-server/issues/166
	// Track if all directives are bypass
	allBypass := true
	for _, rv := range ownerRvInfo {
		// Skip RV bypass directives - device connects directly to Owner, no TO0 needed
		if rv.Bypass {
			slog.Debug("skipping TO0 registration for RV bypass directive")
			continue
		}
		allBypass = false
		if len(rv.URLs) == 0 {
			slog.Error("no usable rendezvous URLs were found for RV directive", "rv", rv)
			continue
		}
		for _, url := range rv.URLs {
			refresh, err := newTO0Client(voucherState, keyState, defaultTTL).RegisterBlob(
				ctx, makeTransport(url.String(), nil, insecureTLS), guid, to2Addrs,
			)
			if err != nil {
				slog.Error("failed registering 'RVTO2Addr' to rendezvous server", "url", url.String(), "error", err)
				continue
			}
			slog.Info("successfully registered 'RVTO2Addr' to rendezvous server", "url", url.String(), "duration", time.Duration(refresh)*time.Second)
			return refresh, nil
		}
	}

	// If all directives were bypass, that's success (no registration needed)
	if allBypass {
		slog.Debug("all RV directives are bypass - no TO0 registration needed")
		return 0, nil
	}

	// Had non-bypass directives but all failed
	return 0, fmt.Errorf("unable to register any 'RVTO2Addr' URL for guid='%s'", guid)
}
