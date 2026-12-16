// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2015-2024 Canonical Ltd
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
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	sys "syscall"

	"github.com/snapcore/snapd/sandbox/apparmor"
	"github.com/snapcore/snapd/sandbox/cgroup"
	"github.com/snapcore/snapd/snap/naming"
	"github.com/snapcore/snapd/strutil"
)

var errNoPeerCredentials = errors.New("no peer credentials found in request context")

type ucrednetContextKey struct{}
type ucrednetInterfacesContextKey struct{}

func ucrednetWithCredentials(ctx context.Context, ucred *ucrednet) context.Context {
	if ucred == nil {
		return ctx
	}
	return context.WithValue(ctx, ucrednetContextKey{}, *ucred)
}

// ucrednetConnContext is provided as snapd's [http.Server.ConnContext]. If the
// connection if of type [ucrednetConn], then we attach a [ucrednet] to the
// connection's [context.Context]. Each HTTP request context is dervived from
// this context.
func ucrednetConnContext(ctx context.Context, conn net.Conn) context.Context {
	uconn, ok := conn.(*ucrednetConn)
	if !ok {
		return ctx
	}
	return ucrednetWithCredentials(ctx, uconn.ucrednet)
}

// ucrednetGet attempts to read the [ucrednet] associated with an HTTP request's
// context. This will be attached to each HTTP request that is served by a
// [ucrednetListener] [net.Listener].
func ucrednetGet(ctx context.Context) (*ucrednet, error) {
	ucred, ok := ctx.Value(ucrednetContextKey{}).(ucrednet)
	if !ok {
		return nil, errNoPeerCredentials
	}
	return &ucred, nil
}

func ucrednetGetWithInterfaces(ctx context.Context) (ucred *ucrednet, ifaces []naming.Interface, err error) {
	ucred, err = ucrednetGet(ctx)
	if err != nil {
		return nil, nil, err
	}
	ifaces, _ = ctx.Value(ucrednetInterfacesContextKey{}).([]naming.Interface)
	return ucred, append([]naming.Interface(nil), ifaces...), nil
}

func ucrednetAttachInterface(ctx context.Context, iface naming.Interface) context.Context {
	ifaces, _ := ctx.Value(ucrednetInterfacesContextKey{}).([]naming.Interface)
	if strutil.ListContains(ifaces, iface) {
		return ctx
	}
	updated := make([]naming.Interface, len(ifaces), len(ifaces)+1)
	copy(updated, ifaces)
	updated = append(updated, iface)
	return context.WithValue(ctx, ucrednetInterfacesContextKey{}, updated)
}

type ucrednet struct {
	securityTag    naming.SecurityTag
	securityTagErr error
	// Uid is the peer user ID obtained from the socket credentials.
	Uid uint32
	// Socket is the local Unix socket path on which the connection was
	// accepted.
	Socket string
	// PIDForPolkit is the peer PID, for use only in polkit authorization.
	PIDForPolkit int32

	untrustedProcessExeName    string
	untrustedProcessExeNameErr error
}

var (
	apparmorLabelFromPid              = apparmor.LabelFromPid
	cgroupProcessPathInTrackingCgroup = cgroup.ProcessPathInTrackingCgroup
)

// resolveSecurityTag captures the process snap security tag. It uses the
// tracking cgroup if AppArmor is unavailable or the label is not a valid snap
// security tag.
func (un *ucrednet) resolveSecurityTag(pid int) {
	// only look up the apparmor label if the kernel supports apparmor.
	_, apparmorErr := apparmor.KernelFeatures()
	if apparmorErr == nil {
		// prefer the apparmor label when it identifies a snap
		var label string
		label, apparmorErr = apparmorLabelFromPid(pid)
		if apparmorErr == nil {
			un.securityTag, apparmorErr = naming.ParseSecurityTag(label)
			if apparmorErr == nil {
				return
			}
		}
	}

	// fall back to cgroups if apparmor is unavailable, the label is unreadable,
	// or the label is not a valid snap security tag.
	path, cgroupErr := cgroupProcessPathInTrackingCgroup(pid)
	if cgroupErr == nil {
		un.securityTag = cgroup.SecurityTagFromCgroupPath(path)
		if un.securityTag != nil {
			return
		}
		cgroupErr = errors.New("cannot find snap security tag")
	}

	// TODO:GOVERSION: use errors.Join
	un.securityTagErr = strutil.JoinErrors(
		fmt.Errorf("apparmor: %w", apparmorErr),
		fmt.Errorf("cgroup: %w", cgroupErr),
	)
}

// InstanceName returns the snap instance name from the captured security tag.
// It returns an error if the name is not available.
func (un *ucrednet) InstanceName() (string, error) {
	tag, err := un.SecurityTag()
	if err != nil {
		return "", err
	}
	return tag.InstanceName(), nil
}

// SecurityTag returns the peer snap security tag captured at acceptance.
// It returns an error if the tag is not available.
func (un *ucrednet) SecurityTag() (naming.SecurityTag, error) {
	if un.securityTagErr != nil {
		return nil, un.securityTagErr
	}
	if un.securityTag == nil {
		return nil, errors.New("security tag is not available")
	}
	return un.securityTag, nil
}

// UntrustedProcessExeName returns the peer executable path captured at
// acceptance. This path must not be used for security checks.
// It returns an error if the path is not available.
func (un *ucrednet) UntrustedProcessExeName() (string, error) {
	if un.untrustedProcessExeName == "" && un.untrustedProcessExeNameErr == nil {
		return "", errors.New("process executable name is not available")
	}
	return un.untrustedProcessExeName, un.untrustedProcessExeNameErr
}

func (un *ucrednet) String() string {
	if un == nil {
		return "snap=;uid=;socket=;"
	}

	var b strings.Builder

	// prefer the snap name if we have it
	if instanceName, err := un.InstanceName(); err == nil {
		fmt.Fprintf(&b, "snap=%s;", instanceName)
	} else {
		fmt.Fprintf(&b, "pid=%d;", un.PIDForPolkit)
	}

	fmt.Fprintf(&b, "uid=%d;socket=%s;", un.Uid, un.Socket)

	return b.String()
}

type ucrednetConn struct {
	net.Conn
	*ucrednet
}

type ucrednetListener struct {
	net.Listener

	idempotClose sync.Once
	closeErr     error
}

var getUcred = sys.GetsockoptUcred
var osReadlink = os.Readlink

func (wl *ucrednetListener) Accept() (net.Conn, error) {
	con, err := wl.Listener.Accept()
	if err != nil {
		return nil, err
	}

	var unet *ucrednet
	if ucon, ok := con.(*net.UnixConn); ok {
		syscallConn, err := ucon.SyscallConn()
		if err != nil {
			return nil, err
		}

		var ucred *sys.Ucred
		scErr := syscallConn.Control(func(fd uintptr) {
			ucred, err = getUcred(int(fd), sys.SOL_SOCKET, sys.SO_PEERCRED)
		})
		if scErr != nil {
			return nil, scErr
		}
		if err != nil {
			return nil, err
		}

		unet = &ucrednet{
			Uid:          ucred.Uid,
			Socket:       ucon.LocalAddr().String(),
			PIDForPolkit: ucred.Pid,
		}

		unet.resolveSecurityTag(int(ucred.Pid))

		// an unreadable executable must not prevent the connection from being served.
		unet.untrustedProcessExeName, unet.untrustedProcessExeNameErr = osReadlink(fmt.Sprintf("/proc/%d/exe", ucred.Pid))
	}

	return &ucrednetConn{con, unet}, nil
}

func (wl *ucrednetListener) Close() error {
	wl.idempotClose.Do(func() {
		wl.closeErr = wl.Listener.Close()
	})
	return wl.closeErr
}
