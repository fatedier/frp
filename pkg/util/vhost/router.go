package vhost

import (
	"cmp"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
)

var ErrRouterConfigConflict = errors.New("router config conflict")

type routerByHTTPUser map[string][]*Router

type Routers struct {
	indexByDomain map[string]routerByHTTPUser

	mutex sync.RWMutex
}

type Router struct {
	domain   string
	location string
	httpUser string

	// store any object here
	payload any
}

func NewRouters() *Routers {
	return &Routers{
		indexByDomain: make(map[string]routerByHTTPUser),
	}
}

// normalizeDomain canonicalises a domain for route registration and lookup.
// A single trailing dot denotes the DNS root and does not identify a
// different host, so "example.com." and "example.com" must match.
func normalizeDomain(domain string) string {
	domain = strings.TrimSuffix(strings.ToLower(domain), ".")
	// A bracketed IPv6 literal ("[::1]") and the bare address ("::1")
	// denote the same host; CanonicalHost returns the bare form.
	if strings.HasPrefix(domain, "[") && strings.HasSuffix(domain, "]") {
		// Only a valid IPv6 literal loses its brackets. A bracketed DNS
		// or wildcard name (e.g. "[*.example.com]") must stay as-is so
		// it cannot become an ordinary route and bypass domain checks.
		if inner := domain[1 : len(domain)-1]; strings.Contains(inner, ":") && net.ParseIP(inner) != nil {
			domain = inner
		}
	}
	return domain
}

func (r *Routers) Add(domain, location, httpUser string, payload any) error {
	domain = normalizeDomain(domain)

	r.mutex.Lock()
	defer r.mutex.Unlock()

	if _, exist := r.exist(domain, location, httpUser); exist {
		return ErrRouterConfigConflict
	}

	routersByHTTPUser, found := r.indexByDomain[domain]
	if !found {
		routersByHTTPUser = make(map[string][]*Router)
	}
	vrs, found := routersByHTTPUser[httpUser]
	if !found {
		vrs = make([]*Router, 0, 1)
	}

	vr := &Router{
		domain:   domain,
		location: location,
		httpUser: httpUser,
		payload:  payload,
	}
	vrs = append(vrs, vr)

	slices.SortFunc(vrs, func(a, b *Router) int {
		return -cmp.Compare(a.location, b.location)
	})

	routersByHTTPUser[httpUser] = vrs
	r.indexByDomain[domain] = routersByHTTPUser
	return nil
}

func (r *Routers) Del(domain, location, httpUser string) {
	domain = normalizeDomain(domain)

	r.mutex.Lock()
	defer r.mutex.Unlock()

	routersByHTTPUser, found := r.indexByDomain[domain]
	if !found {
		return
	}

	vrs, found := routersByHTTPUser[httpUser]
	if !found {
		return
	}
	vrs = slices.DeleteFunc(vrs, func(vr *Router) bool { return vr.location == location })
	if len(vrs) > 0 {
		routersByHTTPUser[httpUser] = vrs
		return
	}
	delete(routersByHTTPUser, httpUser)
	if len(routersByHTTPUser) == 0 {
		delete(r.indexByDomain, domain)
	}
}

// Get returns the best location match for an exact host and exact HTTP user.
// It does not apply all-users, wildcard-domain, or catch-all-domain fallback.
func (r *Routers) Get(host, path, httpUser string) (vr *Router, exist bool) {
	host = normalizeDomain(host)

	r.mutex.RLock()
	defer r.mutex.RUnlock()

	return r.getLocked(host, path, httpUser)
}

// getLocked performs an exact-host lookup; host must already be lower-cased.
func (r *Routers) getLocked(host, path, httpUser string) (vr *Router, exist bool) {
	routersByHTTPUser, found := r.indexByDomain[host]
	if !found {
		return
	}

	vrs, found := routersByHTTPUser[httpUser]
	if !found {
		return
	}

	for _, vr = range vrs {
		if strings.HasPrefix(path, vr.location) {
			return vr, true
		}
	}
	return
}

func (r *Routers) getByRoute(host, path, httpUser string) (*Router, bool) {
	host = normalizeDomain(host)

	r.mutex.RLock()
	defer r.mutex.RUnlock()

	// First we check the full hostname; if it doesn't exist, then check wildcard domains.
	// For example, test.example.com checks *.example.com before falling back to "*".
	vr, ok := r.getExactOrAllUsersLocked(host, path, httpUser)
	if ok {
		return vr, true
	}

	hostSplit := strings.Split(host, ".")
	// Keep two-label hosts out of the wildcard walk, so example.com does not match *.com.
	for len(hostSplit) >= 3 {
		// Replace the leftmost remaining label with the wildcard marker.
		hostSplit[0] = "*"
		host = strings.Join(hostSplit, ".")
		vr, ok = r.getExactOrAllUsersLocked(host, path, httpUser)
		if ok {
			return vr, true
		}
		hostSplit = hostSplit[1:]
	}

	// Finally, try to check if there is one proxy whose domain is "*", which means match all domains.
	return r.getExactOrAllUsersLocked("*", path, httpUser)
}

func (r *Routers) getExactOrAllUsersLocked(host, path, httpUser string) (*Router, bool) {
	vr, ok := r.getLocked(host, path, httpUser)
	if ok {
		return vr, true
	}
	// Try to check if there is one proxy that doesn't specify routeByHTTPUser, it means match all.
	vr, ok = r.getLocked(host, path, "")
	if ok {
		return vr, true
	}
	return nil, false
}

func (r *Routers) exist(host, path, httpUser string) (route *Router, exist bool) {
	routersByHTTPUser, found := r.indexByDomain[host]
	if !found {
		return
	}
	routers, found := routersByHTTPUser[httpUser]
	if !found {
		return
	}

	for _, route = range routers {
		if path == route.location {
			return route, true
		}
	}
	return
}
