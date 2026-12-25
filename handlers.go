package oni

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"git.sr.ht/~mariusor/lw"
	"git.sr.ht/~mariusor/ssm"
	"git.sr.ht/~mariusor/storage-all"
	ct "github.com/elnormous/contenttype"
	vocab "github.com/go-ap/activitypub"
	"github.com/go-ap/auth"
	"github.com/go-ap/client"
	"github.com/go-ap/errors"
	"github.com/go-ap/filters"
	"github.com/go-ap/jsonld"
	"github.com/go-ap/processing"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/mariusor/render"
	"github.com/microcosm-cc/bluemonday"
	"golang.org/x/oauth2"
)

var acceptableErrorMediaTypes = []ct.MediaType{html, applicationJson}

func (o *oni) Error(err error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err == nil {
			o.Logger.WithContext(lw.Ctx{"url": irif(r)}).Errorf("Nil error received when calling Error handler")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		defer o.Logger.WithContext(lw.Ctx{"err": err, "url": irif(r)}).Errorf("Error")

		accepted, _, _ := ct.GetAcceptableMediaType(r, acceptableErrorMediaTypes)
		if accepted.Type == "" || errors.IsRedirect(err) {
			errors.HandleError(err).ServeHTTP(w, r)
			return
		}

		errs := errors.HttpErrors(err)
		status := errors.HttpStatus(err)
		if status == 0 {
			status = http.StatusInternalServerError
		}
		oniFn := template.FuncMap{
			"ONI":   func() vocab.Actor { return o.oniActor(r) },
			"URLS":  actorURLs(o.oniActor(r)),
			"Title": func() string { return http.StatusText(errors.HttpStatus(err)) },
		}
		templatePath := "components/errors"
		wrt := bytes.Buffer{}
		if err = ren.HTML(&wrt, status, templatePath, errs, render.HTMLOptions{Funcs: oniFn}); err != nil {
			errors.HandleError(err).ServeHTTP(w, r)
			return
		}
		w.WriteHeader(status)
		_, _ = io.Copy(w, &wrt)
	}
}

func (o *oni) setupOAuthRoutes(m chi.Router) {
	m.HandleFunc("/oauth/authorize", o.Authorize)
	m.HandleFunc("/oauth/token", o.Token)
	m.HandleFunc("/oauth/client", HandleOAuthClientRegistration(o))
}

func (o *oni) setupRoutes() {
	allowedOrigins := []string{"https://*"}
	if IsDev {
		allowedOrigins = append(allowedOrigins, "http://*")
	}
	c := cors.New(cors.Options{
		AllowedOrigins:   allowedOrigins,
		AllowedMethods:   []string{"GET", "POST", "OPTIONS"},
		AllowedHeaders:   []string{"*"},
		AllowCredentials: true,
		AllowOriginFunc:  checkOriginForBlockedActors,
		MaxAge:           300, // Maximum value not ignored by any of major browsers
		Debug:            IsDev,
	})
	c.Log = corsLogger(o.Logger.WithContext(lw.Ctx{"log": "cors"}).Tracef)

	m := chi.NewMux()

	rl := o.Logger.WithContext(lw.Ctx{"log": "req"})
	m.Use( /*SetRequestHost(o), CleanRequestPath,*/ o.OutOfOrderMw)

	m.Use(Log(rl), c.Handler)

	o.setupActivityPubRoutes(m)
	o.setupOAuthRoutes(m)
	o.setupStaticRoutes(m)
	o.setupWellKnownRoutes(m)

	m.Mount("/debug", middleware.Profiler())

	o.m = m
}

func CleanRequestPath(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rctx := chi.RouteContext(r.Context())

		routePath := rctx.RoutePath
		if routePath == "" {
			if r.URL.RawPath != "" {
				routePath = r.URL.RawPath
			} else {
				routePath = r.URL.Path
			}
		}
		rctx.RoutePath = filepath.Clean(routePath)

		next.ServeHTTP(w, r)
	})
}

func SetRequestHost(f *oni) func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			foundHost := false
			foundForwardedHost := false
			forwardedHost := r.Header.Get("X-Forwarded-Host")
			for _, base := range f.a {
				if strings.Contains(string(base.ID), r.Host) {
					foundHost = true
				}
				if forwardedHost != "" && strings.Contains(string(base.ID), forwardedHost) {
					foundForwardedHost = true
				}
			}

			if !foundHost && foundForwardedHost {
				r = r.WithContext(context.WithValue(r.Context(), "X-Original-Host", r.Host))
				r.Host = forwardedHost
			}

			next.ServeHTTP(w, r)
		})
	}
}

func (o *oni) setupStaticRoutes(m chi.Router) {
	fsServe := HandleStaticAssets(AssetsFS, o.Error)
	m.Handle("/main.js", fsServe)
	m.Handle("/main.js.map", fsServe)
	m.Handle("/main.css", fsServe)
	m.HandleFunc("/icons.svg", fsServe)
	m.HandleFunc("/robots.txt", fsServe)
	m.With(o.MaybeCreateRootActor).HandleFunc("/favicon.ico", o.ServeFavIcon)
}

func (o *oni) setupWellKnownRoutes(m chi.Router) {
	// TODO(marius): we need the nodeinfo handlers also
	m.HandleFunc("/.well-known/webfinger", HandleWebFinger(o))
	m.HandleFunc("/.well-known/host-meta", HandleHostMeta(o))
	m.HandleFunc(NodeInfoDiscoverPath, HandleNodeInfoDiscover(o))
	m.HandleFunc(NodeInfoPath, HandleNodeInfo(o))
	m.With(o.MaybeCreateRootActor).HandleFunc("/.well-known/oauth-authorization-server", HandleOauthAuthorizationServer(o))
}

type corsLogger func(string, ...any)

func (c corsLogger) Printf(f string, v ...any) {
	c(f, v...)
}

func (o *oni) setupActivityPubRoutes(m chi.Router) {
	m.Group(func(m chi.Router) {
		m.Use(o.StopBlocked)
		m.Group(func(m chi.Router) {
			m.Use(o.MaybeCreateRootActor)
			m.Get("/*", o.ActivityPubItem)
			m.Head("/*", o.ActivityPubItem)
		})
		debugRequestMw := processing.RequestToDiskMw(o.StoragePath, InDebugMode.Load)
		m.With(debugRequestMw).Group(func(m chi.Router) {
			m.Method(http.MethodPost, "/*", o.ProcessActivity())
			m.Method(http.MethodPost, "/proxyUrl", o.ProxyURL())
		})
	})
}

var TimeNow = func() time.Time { return time.Now().Truncate(time.Millisecond).UTC() }

func binDataFromItem(it vocab.Item, w io.Writer) (contentType ct.MediaType, updatedAt time.Time, err error) {
	updatedAt = TimeNow()
	err = vocab.OnObject(it, func(ob *vocab.Object) error {
		if !mediaTypes.Match(ob.Type) {
			return errors.UnsupportedMediaTypef("invalid object type: %s", ob.Type)
		}
		if len(ob.Content) == 0 {
			return errors.BadRequestf("invalid object content")
		}
		typ, raw, err := getBinData(ob.Content, ob.MediaType)
		if err != nil {
			return err
		}
		_, err = w.Write(raw)
		if err != nil {
			return err
		}
		contentType, err = ct.ParseMediaType(typ)
		if err != nil {
			return err
		}
		updatedAt = ob.Published
		if !ob.Updated.IsZero() {
			updatedAt = ob.Updated
		}
		return nil
	})
	return contentType, updatedAt, err
}

func (o *oni) ServeBinData(it vocab.Item) http.HandlerFunc {
	if vocab.IsNil(it) {
		return o.Error(errors.NotFoundf("not found"))
	}
	buf := bytes.Buffer{}
	contentType, updatedAt, err := binDataFromItem(it, &buf)
	if err != nil {
		return o.Error(err)
	}

	raw := buf.Bytes()
	eTag := fmt.Sprintf(`"%2x"`, md5.Sum(raw))
	return writeResponse(raw, it.GetType(), updatedAt, contentType.String(), eTag)
}

func sameishIRI(check, colIRI vocab.IRI) bool {
	uc, _ := check.GetID().URL()
	ui, _ := colIRI.URL()
	uc.RawQuery = ""
	ui.RawQuery = ""
	if uc.Path == "/" {
		uc.Path = ""
	}
	if ui.Path == "/" {
		ui.Path = ""
	}
	return strings.EqualFold(uc.String(), ui.String())
}

var orderedCollectionTypes = vocab.ActivityVocabularyTypes{
	vocab.OrderedCollectionPageType, vocab.OrderedCollectionType,
}

var collectionTypes = vocab.ActivityVocabularyTypes{
	vocab.CollectionPageType, vocab.CollectionType,
}

func isActivityProp(prop string) bool {
	return slices.Contains(activitiesProps, prop)
}

func isObjectProp(prop string) bool {
	return slices.Contains(objectProps, prop)
}

func loadItemFromStorage(s storage.ReadStore, iri vocab.IRI, f ...filters.Check) (vocab.Item, error) {
	var isObjProperty bool
	var prop string

	it, err := s.Load(iri, f...)
	if err != nil {
		if !errors.IsNotFound(err) {
			return nil, err
		}

		if isObjProperty, prop = propNameInIRI(iri); isObjProperty {
			it, err = s.Load(vocab.IRI(strings.TrimSuffix(string(iri), prop)), f...)
			if err != nil {
				return nil, err
			}
		}
	}

	if vocab.IsNil(it) {
		return nil, errors.NotFoundf("not found")
	}

	typ := it.GetType()
	switch {
	case orderedCollectionTypes.Match(typ):
		_ = vocab.OnOrderedCollection(it, func(col *vocab.OrderedCollection) error {
			filtered := make(vocab.ItemCollection, 0, len(col.OrderedItems))
			for _, ob := range col.OrderedItems {
				if ob = filters.Checks(f).Run(ob); !vocab.IsNil(ob) {
					filtered = append(filtered, ob)
				} else {
					ob = nil
				}
			}
			col.OrderedItems = filtered
			return nil
		})
	}

	if sameishIRI(it.GetLink(), iri) {
		return it, nil
	}

	if isActivityProp(prop) {
		err = vocab.OnActivity(it, func(act *vocab.Activity) error {
			switch prop {
			case "object":
				it = act.Object
			case "actor":
				it = act.Actor
			case "target":
				it = act.Target
			default:
				return iriNotFound(it.GetLink())
			}
			return nil
		})
	} else if isObjectProp(prop) {
		err = vocab.OnObject(it, func(ob *vocab.Object) error {
			switch prop {
			case "icon":
				it = ob.Icon
			case "image":
				it = ob.Image
			case "attachment":
				it = ob.Attachment
			case "tag":
				it = ob.Tag
			default:
				return iriNotFound(it.GetLink())
			}
			return nil
		})
	}
	if vocab.IsNil(it) || vocab.IsIRI(it) {
		return nil, errors.NotFoundf("not found")
	}
	if vocab.IsIRI(it) && !it.GetLink().Equals(iri, true) {
		it, err = loadItemFromStorage(s, it.GetLink())
	}
	if err != nil {
		return it, errors.NewMovedPermanently(err, it.GetLink().String())
	}
	return it, nil
}

var (
	activitiesProps = []string{"object", "actor", "target"}
	objectProps     = []string{"icon", "image", "attachment", "tag"}

	propertiesThatMightBeObjects = append(activitiesProps, objectProps...)
)

func propNameInIRI(iri vocab.IRI) (bool, string) {
	u, _ := iri.URL()
	base := filepath.Base(u.Path)
	for _, prop := range propertiesThatMightBeObjects {
		if strings.EqualFold(prop, base) {
			return true, prop
		}
	}
	return false, ""
}

var mediaTypes = vocab.ActivityVocabularyTypes{
	vocab.ImageType, vocab.AudioType, vocab.VideoType, vocab.DocumentType,
}

func cleanupMediaObjectFromItem(it vocab.Item) (vocab.Item, error) {
	if it == nil {
		return it, nil
	}
	if vocab.IsCollection(it) {
		err := vocab.OnCollectionIntf(it, cleanupMediaObjectsFromCollection)
		return it, err
	}
	if vocab.ActivityTypes.Match(it.GetType()) {
		err := vocab.OnActivity(it, cleanupMediaObjectFromActivity)
		return it, err
	}
	err := vocab.OnObject(it, cleanupMediaObject)
	return it, err
}

func cleanupMediaObjectsFromCollection(col vocab.CollectionInterface) error {
	errs := make([]error, 0)

	icMediaCleanupFn := func(ic *vocab.ItemCollection) error {
		for i, it := range *ic {
			var err error
			if (*ic)[i], err = cleanupMediaObjectFromItem(it); err != nil {
				errs = append(errs, err)
			}
		}
		return nil
	}
	_ = vocab.OnItemCollection(col, icMediaCleanupFn)
	_ = vocab.OnOrderedCollection(col, func(c *vocab.OrderedCollection) error {
		return icMediaCleanupFn(&c.OrderedItems)
	})
	return errors.Join(errs...)
}

func cleanupMediaObjectFromActivity(act *vocab.Activity) error {
	var err error
	if act.Object, err = cleanupMediaObjectFromItem(act.Object); err != nil {
		return err
	}
	if act.Target, err = cleanupMediaObjectFromItem(act.Target); err != nil {
		return err
	}
	return nil
}

func contentHasBinaryData(nlv vocab.NaturalLanguageValues) bool {
	for _, nv := range nlv {
		if bytes.HasPrefix(nv, []byte("data:")) {
			return true
		}
	}
	return false
}

func cleanupMediaObject(o *vocab.Object) error {
	if contentHasBinaryData(o.Content) {
		// NOTE(marius): remove inline content from media ActivityPub objects
		o.Content = make(vocab.NaturalLanguageValues)
		_ = vocab.OnItem(o.URL, func(u vocab.Item) error {
			if _, ok := u.(vocab.IRI); ok {
				o.URL = o.ID
			}
			_ = vocab.OnObject(u, func(uu *vocab.Object) error {
				uu.ID = o.ID
				return nil
			})
			_ = vocab.OnLink(u, func(uu *vocab.Link) error {
				uu.Href = o.ID
				return nil
			})
			return nil
		})
	}
	var err error
	o.Attachment, err = cleanupMediaObjectFromItem(o.Attachment)
	return err
}

const (
	activityCacheDuration = 8766 * time.Hour // 1 year
	objectCacheDuration   = 168 * time.Hour  // 7 days
)

func (o *oni) ServeActivityPubItem(it vocab.Item) http.HandlerFunc {
	it, _ = cleanupMediaObjectFromItem(it)

	dat, err := jsonld.WithContext(jsonld.IRI(vocab.ActivityBaseURI), jsonld.IRI(vocab.SecurityContextURI)).Marshal(it)
	if err != nil {
		return o.Error(err)
	}

	eTag := fmt.Sprintf(`"%2x"`, md5.Sum(dat))
	updatedAt := TimeNow()
	_ = vocab.OnObject(it, func(o *vocab.Object) error {
		updatedAt = o.Published
		if !o.Updated.IsZero() {
			updatedAt = o.Updated
		}
		return nil
	})
	return writeResponse(dat, it.GetType(), updatedAt, client.ContentTypeJsonLD, eTag)
}

func writeResponse(raw []byte, typ vocab.Typer, updatedAt time.Time, contentType string, eTag string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if vocab.ActivityTypes.Match(typ) {
			w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d, immutable", int(activityCacheDuration.Seconds())))
		} else {
			w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", int(objectCacheDuration.Seconds())))
		}
		w.Header().Set("Vary", "Accept")
		if !updatedAt.IsZero() {
			w.Header().Set("Last-Modified", updatedAt.Format(time.RFC1123))
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("ETag", eTag)
		status := http.StatusOK
		uaHasItem := requestMatchesETag(r.Header, eTag) || requestMatchesLastModified(r.Header, updatedAt)
		if uaHasItem {
			status = http.StatusNotModified
		} else {
			if typ == vocab.TombstoneType {
				status = http.StatusGone
			}
		}

		w.WriteHeader(status)
		if r.Method == http.MethodGet && !uaHasItem {
			_, _ = w.Write(raw)
		}
	}
}

func validContentType(c string) bool {
	if c == client.ContentTypeJsonActivity || c == client.ContentTypeJsonLD {
		return true
	}

	return false
}

var validActivityCollections = vocab.CollectionPaths{vocab.Outbox, vocab.Inbox}

func validActivityCollection(r *http.Request) bool {
	return validActivityCollections.Contains(processing.Typer.Type(r))
}

func (o *oni) ValidateRequest(r *http.Request) (vocab.Actor, error) {
	author := auth.AnonymousActor
	contType := r.Header.Get("Content-Type")
	if r.Method != http.MethodPost {
		return author, errors.MethodNotAllowedf("invalid HTTP method")
	}
	if !validContentType(contType) {
		return author, errors.UnsupportedMediaTypef("invalid object type: %s", contType)
	}
	if !validActivityCollection(r) {
		return author, errors.BadRequestf("invalid collection")
	}

	baseIRIs := make(vocab.IRIs, 0)
	for _, act := range o.a {
		_ = baseIRIs.Append(act.GetID())
	}

	if loaded, ok := r.Context().Value(authorizedActorCtxKey).(vocab.Actor); ok {
		author = loaded
	} else {
		// NOTE(marius): don't use the current oni actor for checking the authorized actor
		// as it might trigger a key fetch loop.
		solver := auth.Verifier(
			auth.WithClient(o.Client(auth.AnonymousActor, lw.Ctx{"log": "keyfetch"})),
			auth.WithStorage(o.Storage),
			auth.WithOAuth2Storage(o.Storage),
			auth.WithLogger(o.Logger.WithContext(lw.Ctx{"log": "auth"})),
		)

		fetched, err := solver.Verify(r)
		if err != nil {
			o.Logger.WithContext(lw.Ctx{"log": "auth", "err": fmt.Sprintf("%+v", err)}).Warnf("Failed to load actor")
		}

		if !vocab.IsNil(fetched) {
			cl := o.Client(o.oniActor(r), lw.Ctx{"log": "actorfetch"})
			act, err := cl.Actor(r.Context(), fetched.GetID())
			if err != nil {
				return author, errors.NewUnauthorized(err, "authorized Actor is invalid")
			}
			if !vocab.IsNil(act) {
				author = *act
			}
		}
	}

	if author.Equals(auth.AnonymousActor) {
		return author, errors.Unauthorizedf("authorized Actor is invalid")
	}

	*r = *r.WithContext(context.WithValue(r.Context(), authorizedActorCtxKey, author))
	return author, nil
}

var (
	applicationJsonActivity = ct.NewMediaType(client.ContentTypeJsonActivity)
	applicationJsonLD       = ct.NewMediaType(client.ContentTypeJsonLD)
	applicationJson         = ct.NewMediaType("application/json")
	fallbackHTML            = ct.NewMediaType("text/html;q=0.1")

	html        = ct.NewMediaType("text/html")
	imageAny    = ct.NewMediaType("image/*")
	audioAny    = ct.NewMediaType("audio/*")
	videoAny    = ct.NewMediaType("video/*")
	pdfDocument = ct.NewMediaType("application/pdf")
)

func checkAcceptMediaType(accepted ct.MediaType) func(check ...ct.MediaType) bool {
	matchFn := accepted.Matches
	return func(toCheck ...ct.MediaType) bool {
		return slices.ContainsFunc(toCheck, matchFn)
	}
}

var iriNotFound = func(iri vocab.IRI) error {
	return errors.NotFoundf("%s not found", iri)
}

func getRequestAcceptedContentType(r *http.Request) func(...ct.MediaType) bool {
	acceptableMediaTypes := []ct.MediaType{applicationJsonLD, applicationJsonActivity, applicationJson, fallbackHTML}
	accepted, _, _ := ct.GetAcceptableMediaType(r, acceptableMediaTypes)
	return checkAcceptMediaType(accepted)
}

func supportedMimeTypeForHTML(mt ct.MediaType) bool {
	return !mt.Matches(pdfDocument)
}

func getItemAcceptedContentType(it vocab.Item, r *http.Request) func(check ...ct.MediaType) bool {
	acceptableMediaTypes := make([]ct.MediaType, 0)

	_ = vocab.OnObject(it, func(ob *vocab.Object) error {
		mt, err := ct.ParseMediaType(string(ob.MediaType))
		if err == nil {
			acceptableMediaTypes = append(acceptableMediaTypes, mt)
		}
		if supportedMimeTypeForHTML(mt) {
			acceptableMediaTypes = append(acceptableMediaTypes, fallbackHTML)
		}
		return nil
	})
	acceptableMediaTypes = append(acceptableMediaTypes, applicationJsonLD, applicationJsonActivity, applicationJson)

	accepted, _, _ := ct.GetAcceptableMediaType(r, acceptableMediaTypes)
	if accepted.Type == "" {
		accepted = fallbackHTML
	}
	return checkAcceptMediaType(accepted)
}

func actorURLs(act vocab.Actor) func() vocab.IRIs {
	urls := make(vocab.IRIs, 0)
	if vocab.IsItemCollection(act.URL) {
		_ = vocab.OnItemCollection(act.URL, func(col *vocab.ItemCollection) error {
			for _, u := range *col {
				_ = urls.Append(u.GetLink())
			}
			return nil
		})
	} else if !vocab.IsNil(act.URL) {
		_ = urls.Append(act.URL.GetLink())
	}
	return func() vocab.IRIs {
		return urls
	}
}

var validActivityTypes = vocab.ActivityVocabularyTypes{
	vocab.CreateType, vocab.UpdateType,
}

var validObjectTypes = vocab.ActivityVocabularyTypes{
	vocab.NoteType, vocab.ArticleType, vocab.ImageType, vocab.AudioType, vocab.VideoType,
	vocab.EventType, vocab.PageType, /*vocab.DocumentType, vocab.CollectionOfItems,*/
}

func filtersCreateUpdate(ff filters.Checks) bool {
	if len(ff) == 0 {
		return true
	}
	for _, vv := range filters.ToValues(filters.TypeChecks(ff...)...) {
		for _, v := range vv {
			t := vocab.ActivityVocabularyType(v)
			if validActivityTypes.Match(t) {
				return true
			}
		}
	}
	return false
}

func iriHasObjectTypeFilter(iri vocab.IRI) bool {
	u, err := iri.URL()
	if err != nil {
		return false
	}
	return u.Query().Has("object.type")
}

func requestMatchesLastModified(h http.Header, updated time.Time) bool {
	modifiedSince := h.Get("If-Modified-Since")
	modSinceTime, err := time.Parse(time.RFC1123, modifiedSince)
	if err != nil {
		return false
	}
	return modSinceTime.Equal(updated) || modSinceTime.After(updated)
}

func requestMatchesETag(h http.Header, eTag string) bool {
	noneMatchValues, ok := h["If-None-Match"]
	if !ok {
		return false
	}

	return slices.Contains(noneMatchValues, eTag)
}

var pushableStaticAssets = [...]string{
	"/main.js", "/main.css", "icons.svg",
}

func tryPushStaticAssets(w http.ResponseWriter, r *http.Request) error {
	pusher, ok := w.(http.Pusher)
	if !ok {
		return nil
	}
	// Push is supported.
	options := &http.PushOptions{
		Header: http.Header{
			"Accept-Encoding": r.Header["Accept-Encoding"],
		},
	}
	errs := make([]error, 0, len(pushableStaticAssets))
	for _, assetPath := range pushableStaticAssets {
		if err := pusher.Push(assetPath, options); err != nil {
			errs = append(errs, errors.Annotatef(err, "failed to push: %s", assetPath))
		}
	}
	return errors.Join(errs...)
}

func (o *oni) ServeHTML(it vocab.Item) http.HandlerFunc {
	templatePath := "components/item"

	updatedAt := TimeNow()
	_ = vocab.OnObject(it, func(o *vocab.Object) error {
		updatedAt = o.Published
		if !o.Updated.IsZero() {
			updatedAt = o.Updated
		}
		return nil
	})
	return func(w http.ResponseWriter, r *http.Request) {
		_ = tryPushStaticAssets(w, r)
		oniActor := o.oniActor(r)
		oniFn := template.FuncMap{
			"ONI":   func() vocab.Actor { return oniActor },
			"URLS":  actorURLs(oniActor),
			"Title": titleFromItem(oniActor, it, r),
			"CurrentURL": func() template.HTMLAttr {
				return template.HTMLAttr(fmt.Sprintf("https://%s%s", r.Host, r.RequestURI))
			},
			"oniCollectionParent": func() vocab.IRI {
				if maybeParent, col := vocab.Split(it.GetID()); col != vocab.Unknown {
					return maybeParent
				}
				return ""
			},
		}
		wrt := bytes.Buffer{}
		if err := ren.HTML(&wrt, http.StatusOK, templatePath, it, render.HTMLOptions{Funcs: oniFn}); err != nil {
			o.Logger.Errorf("Unable to render %s: %s", templatePath, err)
			o.Error(err).ServeHTTP(w, r)
			return
		}

		eTag := fmt.Sprintf(`"%2x"`, md5.Sum(wrt.Bytes()))
		if vocab.ActivityTypes.Match(it.GetType()) {
			w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d, immutable", int(activityCacheDuration.Seconds())))
		} else {
			w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", int(objectCacheDuration.Seconds())))
		}
		w.Header().Set("Vary", "Accept")
		w.Header().Set("ETag", eTag)
		if !updatedAt.IsZero() {
			w.Header().Set("Last-Modified", updatedAt.Format(time.RFC1123))
		}

		status := http.StatusOK
		uaHasItem := requestMatchesETag(r.Header, eTag) || requestMatchesLastModified(r.Header, updatedAt)
		if uaHasItem {
			status = http.StatusNotModified
		} else {
			if it.GetType() == vocab.TombstoneType {
				status = http.StatusGone
			}
		}

		w.WriteHeader(status)
		if r.Method == http.MethodGet && !uaHasItem {
			_, _ = io.Copy(w, &wrt)
		}
	}
}

type _ctxKey string

const authorizedActorCtxKey _ctxKey = "__authorizedActor"
const blockedActorsCtxKey _ctxKey = "__blockedActors"

func (o *oni) loadAuthorizedActor(r *http.Request, oniActor vocab.Actor) (vocab.Actor, error) {
	act, ok := r.Context().Value(authorizedActorCtxKey).(vocab.Actor)
	if ok && !auth.AnonymousActor.Equals(act) {
		return act, nil
	}

	cl := o.Client(oniActor, lw.Ctx{"log": "authorized-actor"})
	initFns := []auth.InitFn{
		auth.WithClient(cl),
		auth.WithStorage(o.Storage), auth.WithOAuth2Storage(o.Storage),
		auth.WithLogger(o.Logger),
	}

	if cookieAuth, _ := r.Cookie("auth"); cookieAuth != nil {
		s := auth.OAuth2(initFns...)
		// NOTE(marius): try to load from encoded token cookie - this happens in the login-link success path
		if rawJson, err := url.QueryUnescape(cookieAuth.Value); err == nil {
			tok := new(oauth2.Token)
			if err = json.Unmarshal([]byte(rawJson), tok); err == nil {
				if act, err = s.VerifyAccessCode(tok.AccessToken); err == nil && !auth.AnonymousActor.Equals(act) {
					return act, nil
				}
			}
		}
	}
	s := auth.Verifier(initFns...)
	maybeAct, err := s.Verify(r)
	if err != nil {
		return act, err
	}
	if auth.AnonymousActor.ID.Equal(maybeAct.GetID()) {
		return act, nil
	}

	dAct, err := cl.Actor(r.Context(), maybeAct.GetID())
	if err != nil {
		return act, err
	}
	return *dAct, nil
}

func checkOriginForBlockedActors(r *http.Request, origin string) bool {
	blocked, ok := r.Context().Value(blockedActorsCtxKey).(vocab.IRIs)
	if ok {
		oIRI := vocab.IRI(origin)
		for _, b := range blocked {
			if b.Contains(oIRI, false) {
				return false
			}
		}
	}
	return true
}

func (o *oni) loadBlockedActors(of vocab.Item) vocab.IRIs {
	var blocked vocab.IRIs
	if res, err := o.Storage.Load(processing.BlockedCollection.IRI(of)); err == nil {
		_ = vocab.OnCollectionIntf(res, func(col vocab.CollectionInterface) error {
			blocked = col.Collection().IRIs()
			return nil
		})
	}
	return blocked
}

func requestRootIRI(r *http.Request) vocab.IRI {
	return vocab.IRI("https://" + r.Host + "/")
}

func uriRootIRI(u *url.URL) vocab.IRI {
	return vocab.IRI(u.Scheme + "://" + u.Host)
}

func (o *oni) MaybeCreateRootActor(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if actor := o.oniActor(r); actor.Equals(auth.AnonymousActor) {
			if actor = CreateBlankActor(o, requestRootIRI(r)); !actor.Equals(auth.AnonymousActor) {
				o.mu.Lock()
				o.a = append(o.a, actor)
				o.mu.Unlock()
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (o *oni) StopBlocked(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oniActor := o.oniActor(r)

		if !oniActor.ID.Equal(vocab.PublicNS) {
			blocked := o.loadBlockedActors(oniActor)
			if len(blocked) > 0 {
				act, err := o.loadAuthorizedActor(r, oniActor)
				if err != nil {
					o.Logger.WithContext(lw.Ctx{"by": oniActor.ID, "log": "auth", "err": err}).Debugf("Failed to load actor")
				}
				ctx := context.WithValue(r.Context(), blockedActorsCtxKey, blocked)
				if !act.ID.Equal(vocab.PublicNS) {
					ctx = context.WithValue(ctx, authorizedActorCtxKey, act)
					for _, blockedIRI := range blocked {
						if blockedIRI.Equal("") || blockedIRI.Equal(vocab.PublicNS) {
							continue
						}
						if act.ID.Contains(blockedIRI, false) {
							o.Logger.WithContext(lw.Ctx{"actor": act.ID, "by": oniActor.ID}).Warnf("Blocked")
							o.Error(errors.NotFoundf("nothing to see here, please move along")).ServeHTTP(w, r)
							return
						}
					}
				}
				r = r.WithContext(ctx)
			}
		}
		next.ServeHTTP(w, r)
	})
}

func hasPath(iri vocab.IRI) bool {
	u, _ := iri.URL()
	if u != nil {
		return u.Path != "" && u.Path != "/"
	}
	return false
}

var needObjectFilterCollections = vocab.CollectionPaths{vocab.Outbox, vocab.Inbox}

func (o *oni) ActivityPubItem(w http.ResponseWriter, r *http.Request) {
	iri := irif(r)

	authActor, _ := o.loadAuthorizedActor(r, o.oniActor(r))

	checks := make(filters.Checks, 0)
	if vocab.ValidCollectionIRI(iri) {
		_, whichCollection := vocab.Split(iri)

		checks = filters.FromValues(r.URL.Query())
		if accepts := getRequestAcceptedContentType(r); accepts(fallbackHTML) {
			switch {
			case needObjectFilterCollections.Contains(whichCollection):
				obChecks := make(filters.Checks, 0)
				obChecks = append(obChecks, filters.NotNilItem)
				if vocab.Outbox == whichCollection {
					// NOTE(marius): when viewing the ONI actor's outbox don't show replies to other objects.
					obChecks = append(obChecks, filters.NilInReplyTo)
				}
				if /*filtersCreateUpdate(checks) &&*/ !iriHasObjectTypeFilter(iri) {
					obChecks = append(obChecks, filters.HasType(validObjectTypes...))
				}
				checks = append(checks, filters.HasType(vocab.CreateType, vocab.UpdateType, vocab.AnnounceType))
				if len(obChecks) > 0 {
					checks = append(checks, filters.Object(obChecks...))
				}
				checks = append(checks, filters.Actor(filters.NotNilItem))
			case vocab.Replies == whichCollection:
				checks = append(checks, filters.NilInReplyTo)
				checks = append(checks, filters.HasType(validObjectTypes...))
			}
		}

		if u, err := iri.URL(); err == nil {
			if !u.Query().Has("maxItems") {
				checks = append(checks, filters.WithMaxCount(MaxItems))
			}
		}
		// NOTE(marius): this extracts the IRI corresponding to the current collection from the authorized actor
		//  and if it matches the current requested IRI, we consider the authorized actor as a-priori valid,
		//  no need for extra checks.
		if col := whichCollection.IRI(authActor); !col.Equal(iri) {
			checks = append(checks, filters.Authorized(authActor.ID))
		}
	} else {
		checks = append(checks, filters.Authorized(authActor.ID))
	}

	it, err := loadItemFromStorage(o.Storage, iri, checks...)
	if err != nil {
		if errors.IsNotFound(err) && len(o.a) == 1 && !hasPath(iri) {
			if a := o.a[0]; !a.ID.Equals(iri, true) {
				if _, cerr := checkIRIResolvesLocally(a.ID); cerr == nil {
					err = errors.NewTemporaryRedirect(err, a.ID.String())
				}
			}
		}
		o.Error(err).ServeHTTP(w, r)
		return
	}

	it = vocab.CleanRecipients(it)
	accepts := getItemAcceptedContentType(it, r)
	switch {
	case !accepts(html) && accepts(imageAny, audioAny, videoAny, pdfDocument):
		o.ServeBinData(it).ServeHTTP(w, r)
	case !accepts(html) && accepts(applicationJsonLD, applicationJsonActivity, applicationJson):
		o.ServeActivityPubItem(it).ServeHTTP(w, r)
	case accepts(html):
		fallthrough
	default:
		o.ServeHTML(it).ServeHTTP(w, r)
	}
}

func (o *oni) oniActor(r *http.Request) vocab.Actor {
	reqIRI := baseIRI(r)
	for _, a := range o.a {
		if reqIRI.Contains(a.ID, false) {
			return a
		}
	}
	result := auth.AnonymousActor
	maybeActor, err := o.Storage.Load(reqIRI)
	if err == nil {
		if actor, err := vocab.ToActor(maybeActor); err == nil && !vocab.IsNil(actor) {
			result = *actor
			o.a = append(o.a, result)
		}
	}
	return result
}

var createTypes = vocab.ActivityVocabularyTypes{vocab.CreateType, vocab.UpdateType}

func typeToString(typ vocab.Typer) string {
	if tt, ok := typ.(vocab.ActivityVocabularyType); ok {
		return string(tt)
	}
	if tt, ok := typ.(vocab.ActivityVocabularyTypes); ok {
		return string(tt[0])
	}
	return ""
}

func titleFromItem(actor vocab.Actor, m vocab.Item, r *http.Request) func() template.HTML {
	title := bluemonday.StripTagsPolicy().Sanitize(vocab.NameOf(m))
	details := ""
	name := bluemonday.StripTagsPolicy().Sanitize(vocab.PreferredNameOf(actor))
	if r != nil {
		path := filepath.Base(r.URL.Path)
		if path == "/" {
			if vocab.ActorTypes.Match(m.GetType()) {
				details = "profile page"
				title = fmt.Sprintf("%s :: fediverse %s", name, details)
			}
		}
		if vocab.ActivityPubCollections.Contains(vocab.CollectionPath(path)) {
			details = "fediverse " + strings.TrimPrefix(r.URL.Path, "/")
		}
	} else {
		currentName := vocab.NameOf(m)
		if currentName != "" {
			details = currentName
		} else {
			details = typeToString(m.GetType())
			if createTypes.Match(m.GetType()) {
				_ = vocab.OnActivity(m, func(act *vocab.Activity) error {
					if act.Object == nil {
						return nil
					}
					currentName = vocab.NameOf(act.Object)
					if currentName == "" {
						currentName = typeToString(act.Object.GetType())
					}
					return nil
				})
				if currentName != "" {
					details += ": " + currentName
				}
			}
			title = fmt.Sprintf("%s :: %s", name, details)
		}
	}

	return func() template.HTML {
		return template.HTML(title)
	}
}

const MaxItems = 20

func acceptFollows(o oni, f vocab.Follow, p *processing.P) error {
	var accepter vocab.Actor
	for _, act := range o.a {
		if toBeFollowed := f.Object.GetID(); act.ID.Equals(toBeFollowed, true) {
			accepter = act
			break
		}
	}

	follower := f.Actor.GetID()
	if vocab.IsNil(accepter) {
		o.Logger.Warnf("Follow object does not match any root actor on this ONI instance")
		return errors.NotFoundf("Follow object Actor not found")
	}

	if blocks := o.loadBlockedActors(accepter); len(blocks) > 0 {
		// NOTE(marius): this should not happen as the StopBlock middleware has kicked in before
		if blocks.Contains(f.Actor) {
			o.Logger.WithContext(lw.Ctx{"blocked": follower}).Warnf("Follow actor is blocked")
			return errors.NotFoundf("Follow object Actor not found")
		}
	}

	accept := new(vocab.Accept)
	accept.Type = vocab.AcceptType
	_ = accept.To.Append(follower)
	accept.InReplyTo = f.GetID()
	accept.Object = f.GetID()

	l := lw.Ctx{"from": follower.GetLink(), "to": accepter.GetLink()}

	f.AttributedTo = accepter.GetLink()
	accept.Actor = accepter

	if _, err := p.ProcessClientActivity(accept, accepter, vocab.Outbox.IRI(accepter)); err != nil {
		o.Logger.WithContext(l).Errorf("Failed processing %T[%s]: %s: %+s", accept, accept.Type, accept.ID, err)
		return err
	}
	o.Logger.WithContext(l).Infof("Accepted Follow: %s", f.ID)
	return nil
}

func (c *Control) IRIHasLocalParent() func(i vocab.IRI) bool {
	return func(i vocab.IRI) bool {
		u, err := i.URL()
		if err != nil {
			return false
		}
		u.Path = "/"
		u.RawQuery = ""
		u.RawFragment = ""
		i = vocab.IRI(u.String())
		if _, err := c.Storage.Load(i); err == nil {
			return true
		}
		return false
	}
}

const (
	jitterDelay = 50 * time.Millisecond

	baseWaitTime = time.Second
	multiplier   = 1.4

	retries = 5
)

func runWithRetry(fn ssm.Fn) ssm.Fn {
	return ssm.After(300*time.Millisecond, ssm.Retry(retries, ssm.BackOff(baseWaitTime, ssm.Jitter(jitterDelay, ssm.Linear(multiplier)), fn)))
}

// actorsCacheClean replaces the matching actor in the cached list oni uses
func (o *oni) actorsCacheClean(which vocab.Item) error {
	for i, a := range o.a {
		if !a.ID.Equals(which.GetID(), true) {
			continue
		}
		return vocab.OnActor(which, func(actor *vocab.Actor) error {
			o.a[i] = *actor
			return nil
		})
	}
	return nil
}

// ProcessActivity handles POST requests to an ActivityPub actor's inbox/outbox, based on the CollectionType
func (o *oni) ProcessActivity() processing.ActivityHandlerFn {
	baseIRIs := make(vocab.IRIs, 0)
	for _, act := range o.a {
		_ = baseIRIs.Append(act.GetID())
	}

	return func(receivedIn vocab.IRI, r *http.Request) (vocab.Item, int, error) {
		var it vocab.Item
		lctx := lw.Ctx{}

		actor := o.oniActor(r)
		lctx["oni"] = actor.GetLink()

		author, err := o.ValidateRequest(r)
		if err != nil {
			lctx["err"] = err.Error()
			o.Logger.WithContext(lctx).Errorf("Failed request validation")
			return it, errors.HttpStatus(err), err
		}

		body, err := io.ReadAll(r.Body)
		if err != nil {
			lctx["err"] = err.Error()
			o.Logger.WithContext(lctx).Errorf("Failed loading body")
			return it, http.StatusBadRequest, errors.NewBadRequest(err, "unable to read request body")
		}
		if len(body) == 0 {
			o.Logger.WithContext(lctx).Errorf("Empty body received")
			return it, http.StatusInternalServerError, errors.Annotatef(err, "unable to read request body")
		}

		if it, err = vocab.UnmarshalJSON(body); err != nil {
			lctx["err"] = err.Error()
			o.Logger.WithContext(lctx).Errorf("Failed unmarshalling jsonld body")
			return it, http.StatusInternalServerError, errors.Annotatef(err, "unable to unmarshal JSON request")
		}
		if vocab.IsNil(it) {
			return it, http.StatusInternalServerError, errors.BadRequestf("unable to unmarshal JSON request")
		}

		oniCollectionCheckFn := func(actor, col vocab.Item) error {
			colIRI := col.GetID()
			switch {
			case processing.IsInbox(colIRI):
				if author.ID.Equals(actor.GetID(), false) {
					return nil
				}
			case processing.IsOutbox(colIRI):
				actorOutboxIRI := vocab.Outbox.IRI(actor)
				if actorOutboxIRI.Equals(colIRI, false) {
					return nil
				}
			}
			return errors.Unauthorizedf("actor is not authorized to access collection %s", colIRI)
		}

		processor := processing.New(
			processing.WithIDGenerator(GenerateID),
			processing.WithLogger(o.Logger.WithContext(lctx, lw.Ctx{"log": "processing"})),
			processing.WithClient(o.Client(actor, lctx)),
			processing.WithStorage(o.Storage),
			processing.WithLocalIRIChecker(o.IRIHasLocalParent()),
			processing.WithTimeFn(TimeNow),
			processing.WithCollectionAuthorizationCheck(oniCollectionCheckFn),
		)

		if it, err = processor.ProcessActivity(it, author, receivedIn); err != nil {
			o.Logger.WithContext(lctx, lw.Ctx{"err": err.Error()}).Errorf("Failed processing activity")
			return it, http.StatusBadRequest, errors.Annotatef(err, "Can't save %q activity to %s", it.GetType(), receivedIn)
		}

		// NOTE(marius): if we received a Follow from a remote actor we automatically Accept
		if processing.IsInbox(receivedIn) && it.GetType() == vocab.FollowType {
			defer func() {
				go ssm.Run(context.Background(), runWithRetry(func(ctx context.Context) ssm.Fn {
					l := lw.Ctx{}
					err := vocab.OnActivity(it, func(a *vocab.Activity) error {
						l["from"] = a.Actor.GetLink()
						l["to"] = a.Object.GetLink()
						return acceptFollows(*o, *a, processor)
					})
					if err != nil {
						l["err"] = err.Error()
						o.Logger.WithContext(lctx, l).Errorf("Unable to automatically accept follow")
					}
					return ssm.End
				}))
			}()
		}
		if processing.IsOutbox(receivedIn) && it.GetType() == vocab.UpdateType {
			// NOTE(marius): if we updated one of the main actors, we replace it in the array
			_ = vocab.OnActivity(it, func(upd *vocab.Activity) error {
				return o.actorsCacheClean(upd.Object)
			})
		}

		status := http.StatusCreated
		if it.GetType() == vocab.DeleteType {
			status = http.StatusGone
		}

		return it, status, nil
	}
}

var InMaintenanceMode = atomic.Bool{}
var InDebugMode = atomic.Bool{}

func (o *oni) OutOfOrderMw(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if InMaintenanceMode.Load() {
			o.Error(errors.ServiceUnavailablef("temporarily out of order")).ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ProxyURL
// Endpoint URI so this actor's clients may access remote ActivityStreams objects which require authentication to access.
// To use this endpoint, the client posts an x-www-form-urlencoded id parameter with the value being the id of the
// requested ActivityStreams object.
//
// https://www.w3.org/TR/activitypub/#proxyUrl
func (o *oni) ProxyURL() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if contentType := r.Header.Get("Content-Type"); contentType != "application/x-www-form-urlencoded" {
			errors.HandleError(errors.UnsupportedMediaTypef("content type is not supported by the proxy")).ServeHTTP(w, r)
			return
		}
		lctx := lw.Ctx{}
		id := r.FormValue("id")
		if id == "" {
			errors.HandleError(errors.NotFoundf(`invalid 'id' value for proxy retrieval`)).ServeHTTP(w, r)
			return
		}

		// NOTE(marius): if we can load a valid actor from the request, we use it for fetching the/
		// remote resource pointed at by "id"
		actor := o.oniActor(r)

		authorized := auth.AnonymousActor
		if stored, ok := r.Context().Value(authorizedActorCtxKey).(vocab.Actor); ok {
			authorized = stored
		}
		lCtx := lw.Ctx{"iri": id, "actor": authorized.ID}

		cl := o.Client(actor, lctx)

		proxyReq, err := cl.FetchRequest(r.Context(), id)
		if err != nil {
			errors.HandleError(err).ServeHTTP(w, r)
			return
		}

		res, err := cl.Do(proxyReq)
		if err != nil {
			errors.HandleError(err).ServeHTTP(w, r)
			return
		}
		defer res.Body.Close()

		ll := o.Logger.WithContext(lCtx, lw.Ctx{"status": res.Status})
		logFn := ll.Infof
		if res.StatusCode > http.StatusOK {
			logFn = ll.Warnf
		}
		logFn("request proxied")

		for k, v := range res.Header {
			for _, vv := range v {
				w.Header().Set(k, vv)
			}
		}

		w.WriteHeader(res.StatusCode)
		if _, err = io.Copy(w, res.Body); err != nil {
			ll.WithContext(lw.Ctx{"err": err}).Warnf("unable to passthrough the response body")
		}
	})
}
