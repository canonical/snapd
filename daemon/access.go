// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2021-2024 Canonical Ltd
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU General Public License version 3 as
 * published by the Free Software Foundation.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU General Public License for more details.
 *
 * You should have received a copy of the GNU General Public License
 * along with this program.  If not, see <http://www.gnu.org/licenses/>.
 *
 */

package daemon

import (
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strconv"

	"github.com/snapcore/snapd/client"
	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/interfaces"
	"github.com/snapcore/snapd/logger"
	"github.com/snapcore/snapd/overlord/auth"
	"github.com/snapcore/snapd/overlord/ifacestate"
	"github.com/snapcore/snapd/polkit"
	"github.com/snapcore/snapd/seclog"
	"github.com/snapcore/snapd/snap/naming"
	"github.com/snapcore/snapd/strutil"
)

var polkitCheckAuthorization = polkit.CheckAuthorization

var checkPolkitAction = checkPolkitActionImpl

func checkPolkitActionImpl(r *http.Request, ucred *ucrednet, action string) *apiError {
	var flags polkit.CheckFlags
	allowHeader := r.Header.Get(client.AllowInteractionHeader)
	if allowHeader != "" {
		if allow, err := strconv.ParseBool(allowHeader); err != nil {
			logger.Noticef("error parsing %s header: %s", client.AllowInteractionHeader, err)
		} else if allow {
			flags |= polkit.CheckAllowInteraction
		}
	}
	// Pass both pid and uid from the peer ucred to avoid pid race
	switch authorized, err := polkitCheckAuthorization(ucred.PIDForPolkit, ucred.Uid, action, nil, flags); err {
	case nil:
		if authorized {
			// polkit says user is authorised
			return nil
		}
	case polkit.ErrDismissed:
		return AuthCancelled("cancelled")
	default:
		logger.Noticef("polkit error: %s", err)
	}
	return Unauthorized("access denied")
}

// accessChecker checks whether a particular request is allowed.
//
// An access checker will either allow a request, deny it, or return
// accessUnknown, which indicates the decision should be delegated to
// the next access checker.
type accessChecker interface {
	CheckAccess(d *Daemon, r *http.Request, ucred *ucrednet, user *auth.UserState, rec *authzRecorder) *apiError
}

// setAccessLevel stores the access level for this check. The record*IfAudited
// methods audit only authenticated and root checks.
func (rec *authzRecorder) setAccessLevel(level accessLevel) {
	rec.level = level
}

func (rec *authzRecorder) audited() bool {
	return rec.level == accessLevelAuthenticated || rec.level == accessLevelRoot
}

func (rec *authzRecorder) recordDeniedIfAudited(reason seclog.DenialReason) {
	if rec.audited() {
		rec.recordDenied(reason)
	}
}

func (rec *authzRecorder) recordGrantedIfAudited(reason seclog.GrantReason, iface naming.Interface, side seclog.InterfaceSide) {
	if rec.audited() {
		rec.recordGranted(reason, iface, side)
	}
}

func (rec *authzRecorder) recordDeniedMissingInterfaceIfAudited(side seclog.InterfaceSide) {
	if !rec.audited() {
		return
	}
	switch side {
	case seclog.InterfaceSidePlug:
		rec.recordDenied(seclog.DenialMissingInterfacePlug)
	case seclog.InterfaceSideSlot:
		rec.recordDenied(seclog.DenialMissingInterfaceSlot)
	}
}

// requireSockets ensures the request was received via one of the specified sockets.
func requireSockets(ucred *ucrednet, sockets []string, rec *authzRecorder) *apiError {
	if ucred == nil {
		rec.recordDeniedIfAudited(seclog.DenialNoPeerCredentials)
		return Forbidden("access denied")
	}

	if !strutil.ListContains(sockets, ucred.Socket) {
		rec.recordDeniedIfAudited(seclog.DenialSocketNotPermitted)
		return Forbidden("access denied")
	}

	return nil
}

type accessLevel string

const (
	accessLevelRoot          accessLevel = "root"
	accessLevelAuthenticated accessLevel = "authenticated"
	accessLevelOpen          accessLevel = "open"
)

type accessOptions struct {
	AccessLevel     accessLevel
	Sockets         []string
	InterfaceAccess *interfaceAccessReqs
	PolkitAction    string
}

func (o accessOptions) validate() error {
	switch o.AccessLevel {
	case accessLevelRoot, accessLevelAuthenticated, accessLevelOpen:
	default:
		return fmt.Errorf("unexpected access level %q", o.AccessLevel)
	}

	if len(o.Sockets) == 0 {
		return errors.New("no sockets specified")
	}
	for _, socket := range o.Sockets {
		switch socket {
		case dirs.SnapdSocket, dirs.SnapSocket:
		default:
			return fmt.Errorf("unexpected socket %q", socket)
		}
	}

	return nil
}

func checkAccess(d *Daemon, r *http.Request, ucred *ucrednet, user *auth.UserState, opts accessOptions, rec *authzRecorder) *apiError {
	if err := opts.validate(); err != nil {
		return InternalError(err.Error())
	}

	rec.setAccessLevel(opts.AccessLevel)
	if rspe := requireSockets(ucred, opts.Sockets, rec); rspe != nil {
		return rspe
	}

	var ifaceMatch interfaceAccessMatch
	if opts.InterfaceAccess != nil {
		// No interface checks are made if request is coming from snapd.socket
		// to account for the snapd-control interface.
		var rspe *apiError
		ifaceMatch, rspe = requireInterfaceApiAccess(d, r, ucred, *opts.InterfaceAccess, rec, opts.AccessLevel)
		if rspe != nil {
			return rspe
		}
	}

	if opts.AccessLevel == accessLevelOpen {
		return nil
	}

	iface := ifaceMatch.MatchedIface
	side := ifaceMatch.Side

	if opts.AccessLevel == accessLevelAuthenticated && user != nil {
		// user != nil means we have an authenticated user
		rec.recordGrantedIfAudited(seclog.GrantUserAuth, iface, side)
		return nil
	}

	if ucred.Uid == 0 {
		rec.recordGrantedIfAudited(seclog.GrantRootAuth, iface, side)
		return nil
	}

	// We check polkit last because it may result in the user
	// being prompted for authorisation. This should be avoided if
	// access is otherwise granted.
	if opts.PolkitAction != "" {
		rspe := checkPolkitAction(r, ucred, opts.PolkitAction)
		if rspe == nil {
			rec.recordGrantedIfAudited(seclog.GrantPolkitAuth, iface, side)
		} else if rspe.Kind == client.ErrorKindAuthCancelled {
			rec.recordDeniedIfAudited(seclog.DenialPolkitCancelled)
		} else {
			rec.recordDeniedIfAudited(seclog.DenialPolkitAuth)
		}
		return rspe
	}

	// The denial reason follows the access level. The HTTP status is
	// unchanged: an interface check still answers 401 when the level is root.
	// XXX: when to 403 vs 401?
	reason := seclog.DenialRootAuth
	if opts.AccessLevel == accessLevelAuthenticated {
		reason = seclog.DenialUserAuth
	}
	rec.recordDeniedIfAudited(reason)
	if opts.AccessLevel == accessLevelAuthenticated || opts.InterfaceAccess != nil {
		return Unauthorized("access denied")
	}
	return Forbidden("access denied")
}

// openAccess allows requests without authentication, provided they
// have peer credentials and were not received on snapd-snap.socket
type openAccess struct{}

func (ac openAccess) CheckAccess(d *Daemon, r *http.Request, ucred *ucrednet, user *auth.UserState, rec *authzRecorder) *apiError {
	opts := accessOptions{
		AccessLevel: accessLevelOpen,
		Sockets:     []string{dirs.SnapdSocket},
	}
	return checkAccess(d, r, ucred, user, opts, rec)
}

// authenticatedAccess allows requests from authenticated users,
// provided they were not received on snapd-snap.socket
//
// A user is considered authenticated if they provide a macaroon, are
// the root user according to peer credentials, or granted access by
// Polkit.
type authenticatedAccess struct {
	// Polkit is an optional polkit action to check as fallback
	// if the user is not root or does not provide a macaroon.
	//
	// Note: The specified polkit action must require auth_admin
	// to avoid compromising security.
	Polkit string
}

func (ac authenticatedAccess) CheckAccess(d *Daemon, r *http.Request, ucred *ucrednet, user *auth.UserState, rec *authzRecorder) *apiError {
	opts := accessOptions{
		AccessLevel:  accessLevelAuthenticated,
		Sockets:      []string{dirs.SnapdSocket},
		PolkitAction: ac.Polkit,
	}
	return checkAccess(d, r, ucred, user, opts, rec)
}

// rootAccess allows requests from the root uid, provided they
// were not received on snapd-snap.socket
type rootAccess struct{}

func (ac rootAccess) CheckAccess(d *Daemon, r *http.Request, ucred *ucrednet, user *auth.UserState, rec *authzRecorder) *apiError {
	opts := accessOptions{
		AccessLevel: accessLevelRoot,
		Sockets:     []string{dirs.SnapdSocket},
	}
	return checkAccess(d, r, ucred, user, opts, rec)
}

// snapAccess allows requests from the snapd-snap.socket only.
type snapAccess struct{}

func (ac snapAccess) CheckAccess(d *Daemon, r *http.Request, ucred *ucrednet, user *auth.UserState, rec *authzRecorder) *apiError {
	opts := accessOptions{
		AccessLevel: accessLevelOpen,
		Sockets:     []string{dirs.SnapSocket},
	}
	return checkAccess(d, r, ucred, user, opts, rec)
}

var requireInterfaceApiAccess = requireInterfaceApiAccessImpl

type interfaceAccessReqs struct {
	// Interfaces is a list of interfaces, at least one of which must be
	// connected
	Interfaces []naming.Interface

	// Slot when true, the snap must appear on the slot side
	Slot bool
	// Plug when true, the snap must appear on the plug side
	Plug bool
}

// interfaceAccessMatch carries a matched interface connection for the grant reason.
// The access decision itself is the *apiError returned alongside it.
type interfaceAccessMatch struct {
	MatchedIface naming.Interface
	Side         seclog.InterfaceSide
}

func requireInterfaceApiAccessImpl(d *Daemon, r *http.Request,
	ucred *ucrednet, req interfaceAccessReqs, rec *authzRecorder, level accessLevel,
) (interfaceAccessMatch, *apiError) {
	rec.setAccessLevel(level)

	var side seclog.InterfaceSide
	switch {
	case req.Plug && req.Slot:
		return interfaceAccessMatch{}, InternalError("snap cannot be specified on both sides of the connection")
	case req.Plug:
		side = seclog.InterfaceSidePlug
	case req.Slot:
		side = seclog.InterfaceSideSlot
	default:
		return interfaceAccessMatch{}, InternalError("required connection side is unspecified")
	}

	if len(req.Interfaces) == 0 {
		return interfaceAccessMatch{}, InternalError("interfaces access check, but interfaces list is empty")
	}

	if ucred == nil {
		rec.recordDeniedIfAudited(seclog.DenialNoPeerCredentials)
		return interfaceAccessMatch{}, Forbidden("access denied")
	}

	switch ucred.Socket {
	case dirs.SnapdSocket:
		// Allow access on main snapd.socket
		return interfaceAccessMatch{}, nil

	case dirs.SnapSocket:
		// Handled below
	default:
		rec.recordDeniedIfAudited(seclog.DenialSocketNotPermitted)
		return interfaceAccessMatch{}, Forbidden("access denied")
	}

	// access on snapd-snap.socket requires a known snap and a connected interface.
	instanceName, err := ucred.InstanceName()
	if err != nil {
		// The plug or slot check cannot run without a snap name, so this is
		// not an interface denial and nothing is recorded.
		logger.Noticef("cannot determine snap name: %v", err)
		return interfaceAccessMatch{}, Forbidden("cannot determine snap name")
	}

	st := d.state
	st.Lock()
	defer st.Unlock()
	conns, err := ifacestate.ConnectionStates(st)
	if err != nil {
		return interfaceAccessMatch{}, Forbidden("internal error: cannot get connections: %s", err)
	}
	var match interfaceAccessMatch
	matched := map[naming.Interface]bool{}
	for refStr, connState := range conns {
		if !connState.Active() || !strutil.ListContains(req.Interfaces, connState.Interface) {
			continue
		}
		connRef, err := interfaces.ParseConnRef(refStr)
		if err != nil {
			return interfaceAccessMatch{}, Forbidden("internal error: %s", err)
		}
		matchOnSlot := req.Slot && connRef.SlotRef.Snap.String() == instanceName
		matchOnPlug := req.Plug && connRef.PlugRef.Snap.String() == instanceName
		if matchOnPlug || matchOnSlot {
			*r = *r.WithContext(ucrednetAttachInterface(r.Context(), connState.Interface))
			// Do not return here, but keep processing connections for the side
			// effect of attaching all connected interfaces we asked for to the
			// request context.
			matched[connState.Interface] = true
		}
	}
	if len(matched) == 0 {
		rec.recordDeniedMissingInterfaceIfAudited(side)
		return interfaceAccessMatch{}, Forbidden("access denied")
	}
	// Cite the earliest allow-list entry that matched. Connection-map
	// iteration order must not decide the interface named in the grant.
	for _, iface := range req.Interfaces {
		if matched[iface] {
			match.MatchedIface = iface
			match.Side = side
			break
		}
	}
	return match, nil
}

// interfaceOpenAccess behaves like openAccess, but allows requests from
// snapd-snap.socket for snaps that plug one of the provided interfaces.
type interfaceOpenAccess struct {
	Interfaces []naming.Interface
}

func (ac interfaceOpenAccess) CheckAccess(d *Daemon, r *http.Request, ucred *ucrednet, user *auth.UserState, rec *authzRecorder) *apiError {
	opts := accessOptions{
		AccessLevel: accessLevelOpen,
		Sockets:     []string{dirs.SnapdSocket, dirs.SnapSocket},
		InterfaceAccess: &interfaceAccessReqs{
			Interfaces: ac.Interfaces,
			Plug:       true,
		},
	}
	return checkAccess(d, r, ucred, user, opts, rec)
}

// interfaceAuthenticatedAccess behaves like authenticatedAccess, but also
// allows requests from snapd-snap.socket that plug one of the provided
// interfaces.
type interfaceAuthenticatedAccess struct {
	Interfaces []naming.Interface
	// Polkit is an optional polkit action to check as fallback
	// if the user is not root or does not provide a macaroon.
	//
	// Note: The specified polkit action must require auth_admin
	// to avoid compromising security.
	Polkit string
}

func (ac interfaceAuthenticatedAccess) CheckAccess(d *Daemon, r *http.Request, ucred *ucrednet, user *auth.UserState, rec *authzRecorder) *apiError {
	opts := accessOptions{
		AccessLevel: accessLevelAuthenticated,
		Sockets:     []string{dirs.SnapdSocket, dirs.SnapSocket},
		InterfaceAccess: &interfaceAccessReqs{
			Interfaces: ac.Interfaces,
			Plug:       true,
		},
		PolkitAction: ac.Polkit,
	}
	return checkAccess(d, r, ucred, user, opts, rec)
}

// interfaceProviderRootAccess behaves like rootAccess, but also allows requests
// over snapd-snap.socket for snaps that have a connection of specific interface
// and are present on the slot side of that connection.
type interfaceProviderRootAccess struct {
	Interfaces []naming.Interface
}

func (ac interfaceProviderRootAccess) CheckAccess(d *Daemon, r *http.Request, ucred *ucrednet, user *auth.UserState, rec *authzRecorder) *apiError {
	opts := accessOptions{
		AccessLevel: accessLevelRoot,
		Sockets:     []string{dirs.SnapdSocket, dirs.SnapSocket},
		InterfaceAccess: &interfaceAccessReqs{
			Interfaces: ac.Interfaces,
			Slot:       true,
		},
	}
	return checkAccess(d, r, ucred, user, opts, rec)
}

// interfaceRootAccess behaves like rootAccess, but also allows requests
// over snapd-snap.socket for snaps that have a connection of specific interface
// and are present on the plug side of that connection.
//
// A user is considered authenticated if they are the root user according to
// peer credentials, or granted access by Polkit.
type interfaceRootAccess struct {
	Interfaces []naming.Interface
	// Polkit is an optional polkit action to check as fallback
	// if the user is not root.
	// In most cases it is preferred to set Polkit since snaps
	// are not usually running as root.
	//
	// Note: The specified polkit action must require auth_admin
	// to avoid compromising security.
	Polkit string
}

func (ac interfaceRootAccess) CheckAccess(d *Daemon, r *http.Request, ucred *ucrednet, user *auth.UserState, rec *authzRecorder) *apiError {
	opts := accessOptions{
		AccessLevel: accessLevelRoot,
		Sockets:     []string{dirs.SnapdSocket, dirs.SnapSocket},
		InterfaceAccess: &interfaceAccessReqs{
			Interfaces: ac.Interfaces,
			Plug:       true,
		},
		PolkitAction: ac.Polkit,
	}
	return checkAccess(d, r, ucred, user, opts, rec)
}

// byActionAccess is an access checker multiplexer. The correct
// access checker is chosen based on the "action" field in the
// incoming request.
type byActionAccess struct {
	// ByAction maps from detected request action to access checker.
	ByAction map[string]accessChecker
	// Default is the fallback access checker if no action was matched or
	// if request does not use json.
	//
	// This can only be one of:
	//   - rootAccess
	//   - interfaceRootAccess
	//   - interfaceProviderRootAccess
	Default accessChecker
}

func (ac byActionAccess) CheckAccess(d *Daemon, r *http.Request, ucred *ucrednet, user *auth.UserState, rec *authzRecorder) *apiError {
	switch ac.Default.(type) {
	// TODO: If less strict interfaces are needed as defaults then
	// we might need to introduce access checker sorting so that the
	// default access checker is at least as strict as the strictest
	// action access checker.
	case rootAccess, interfaceRootAccess, interfaceProviderRootAccess:
	default:
		return InternalError("internal error: default access checker must have root-level access: got %T", ac.Default)
	}

	contentType := r.Header.Get("Content-Type")
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		logger.Noticef("cannot parse content type %q for request %q: %v", contentType, r.URL, err)
		return ac.Default.CheckAccess(d, r, ucred, user, rec)
	}

	switch mediaType {
	case "application/json":
		action, err := actionResultFromContext(r.Context())
		switch {
		case errors.Is(err, errActionResultNotCached):
			return InternalError(err.Error())
		case err != nil:
			return BadRequest(err.Error())
		}
		checker := ac.ByAction[action]
		if checker == nil {
			return ac.Default.CheckAccess(d, r, ucred, user, rec)
		}
		return checker.CheckAccess(d, r, ucred, user, rec)
	default:
		return ac.Default.CheckAccess(d, r, ucred, user, rec)
	}
}
