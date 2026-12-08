/*
 * This file is part of the KubeVirt project
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 *
 * Copyright The KubeVirt Authors.
 *
 */

package virtexportserver

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	golog "log"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"

	backupv1 "kubevirt.io/api/backup/v1beta1"
	virtv1 "kubevirt.io/api/core/v1"
	"kubevirt.io/client-go/log"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"

	"kubevirt.io/kubevirt/pkg/storage/nbdclient"

	"kubevirt.io/kubevirt/pkg/storage/export/export"
	"kubevirt.io/kubevirt/pkg/storage/oci"
	storageutils "kubevirt.io/kubevirt/pkg/storage/utils"
)

const (
	authHeader              = "x-kubevirt-export-token"
	manifestCmBasePath      = "/manifest_data/"
	vmManifestPath          = manifestCmBasePath + "virtualmachine-manifest"
	vmTemplateManifestPath  = manifestCmBasePath + "virtualmachinetemplate-manifest"
	internalLinkPath        = manifestCmBasePath + "internal_host"
	internalCaConfigMapPath = manifestCmBasePath + "internal_ca_cm"
	externalLinkPath        = manifestCmBasePath + "external_host"
	externalCaConfigMapPath = manifestCmBasePath + "external_ca_cm"
	exportNamePath          = manifestCmBasePath + "export-name"

	external = "/external"
	internal = "/internal"

	backupSourceUnavailable = "Backup NBD server is not serving"

	defaultMapPageSize = 512
	nbdServingTimeout  = 10 * time.Second
)

var (
	h2DummyAddr = &net.TCPAddr{}
)

type TokenGetterFunc func() (string, error)

type ExportServerConfig struct {
	Deadline time.Time

	ListenAddr string

	CertFile, KeyFile   string
	BackupCACert        []byte
	TLSMinVersion       uint16
	TLSCipherSuites     []uint16
	TLSCurvePreferences []tls.CurveID

	TokenFile string

	NBDSocket        string
	BackupCheckpoint string

	OfflineBackup         bool
	BackupStatePath       string
	SocketDir             string
	BackupBaseCheckpoint  string
	BackupMode            string
	BackupTargetDir       string
	BackupName            string
	BackupTracked         bool
	BackupKeepCheckpoints []string

	Paths *export.ServerPaths

	// unit testing helpers
	ArchiveHandler     func(string) http.Handler
	DirHandler         func(string, string) http.Handler
	FileHandler        func(string) http.Handler
	GzipHandler        func(string) http.Handler
	VmHandler          func([]export.VolumeInfo, func() (string, error), func() (*corev1.ConfigMap, error)) http.Handler
	TokenSecretHandler func(TokenGetterFunc) http.Handler
	OCIHandler         func(*oci.Builder) http.Handler
	CommandRunner      commandRunner

	PermissionChecker func(string) bool

	TokenGetter TokenGetterFunc
}

type readinessGate func() (string, bool)

// nbdSource is the part of the NBD client the backup endpoints use.
type nbdSource interface {
	Serving(timeout time.Duration) error
	Map(ctx context.Context, exportName, bitmapName string, offset, length uint64) iter.Seq2[nbdclient.Extent, error]
	Read(ctx context.Context, exportName string, offset, length uint64, w io.Writer) error
}

type Route struct {
	Pattern string
	Handler http.Handler
}

type Component interface {
	Routes() []Route
}

type exportServer struct {
	ExportServerConfig
	components     []Component
	handler        http.Handler
	readinessGates []readinessGate

	nbdSource  nbdSource
	ociBuilder *oci.Builder

	offline *offlineDataPlane
}

var defaultListenAddr = fmt.Sprintf(":%d", export.ExportServerPort)

func Run(ctx context.Context) error {
	var env envReader
	if os.Getenv("OFFLINE_BACKUP_TYPE_PROBE") == "true" {
		log.Log.Info("Probing offline backup volume types")
		paths := export.CreateServerPaths(export.EnvironToMap())
		statePath := env.required("BACKUP_STATE_PATH")
		if err := errors.Join(env.errs...); err != nil {
			return err
		}
		return RunOfflineVolumeTypeProbe(ctx, paths, statePath, os.Getenv("BACKUP_BASE_CHECKPOINT"))
	}

	log.Log.Info("Starting export server")

	config := ExportServerConfig{
		CertFile:            env.required("CERT_FILE"),
		KeyFile:             env.required("KEY_FILE"),
		Deadline:            env.deadline(),
		ListenAddr:          getListenAddr(),
		TokenFile:           env.required("TOKEN_FILE"),
		Paths:               export.CreateServerPaths(export.EnvironToMap()),
		TLSMinVersion:       getTLSMinVersion(),
		TLSCipherSuites:     getTLSCipherSuites(),
		TLSCurvePreferences: getTLSCurvePreferences(),
	}
	if len(config.Paths.Backups) > 0 {
		config.BackupCheckpoint = getBackupCheckpoint()
		if os.Getenv("OFFLINE_BACKUP") == "true" {
			config.OfflineBackup = true
			config.BackupStatePath = env.required("BACKUP_STATE_PATH")
			config.SocketDir = env.required("SOCKET_DIR")
			config.BackupBaseCheckpoint = os.Getenv("BACKUP_BASE_CHECKPOINT")
			config.BackupTracked = os.Getenv("BACKUP_TRACKED") == "true"
			config.BackupKeepCheckpoints = getBackupKeepCheckpoints()
			config.BackupMode = os.Getenv("BACKUP_MODE")
			if config.BackupMode == string(backupv1.PushMode) {
				config.BackupTargetDir = env.required("BACKUP_TARGET_DIR")
				config.BackupName = env.required("BACKUP_NAME")
			}
		} else {
			config.NBDSocket = env.required("BACKUP_NBD_SOCKET")
		}
	}
	if err := errors.Join(env.errs...); err != nil {
		return err
	}
	server, err := NewExportServer(config)
	if err != nil {
		return err
	}
	return server.Run(ctx)
}

type envReader struct {
	errs []error
}

func (e *envReader) required(name string) string {
	value := os.Getenv(name)
	if value == "" {
		e.errs = append(e.errs, fmt.Errorf("%s is not set", name))
	}
	return value
}

func (e *envReader) deadline() time.Time {
	value := os.Getenv("DEADLINE")
	if value == "" {
		return time.Time{}
	}
	deadline, err := time.Parse(time.RFC3339, value)
	if err != nil {
		e.errs = append(e.errs, fmt.Errorf("invalid DEADLINE: %w", err))
	}
	return deadline
}

func getListenAddr() string {
	addr := os.Getenv("LISTEN_ADDR")
	if addr != "" {
		return addr
	}
	return defaultListenAddr
}

func getBackupCheckpoint() string {
	checkpointName := os.Getenv("BACKUP_CHECKPOINT")
	return checkpointName
}

func getBackupKeepCheckpoints() []string {
	raw := os.Getenv("BACKUP_KEEP_CHECKPOINTS")
	if raw == "" {
		return nil
	}
	return strings.Split(raw, ",")
}

func getTLSMinVersion() uint16 {
	env := os.Getenv("TLS_MIN_VERSION")
	if env == "" {
		return tls.VersionTLS12
	}
	v, err := strconv.ParseUint(env, 10, 16)
	if err != nil {
		log.Log.Warningf("Failed to parse TLS_MIN_VERSION %q: %v", env, err)
		return tls.VersionTLS12
	}
	return uint16(v)
}

func getTLSCipherSuites() []uint16 {
	env := os.Getenv("TLS_CIPHER_SUITES")
	if env == "" {
		return nil
	}
	var ids []uint16
	if err := json.Unmarshal([]byte(env), &ids); err != nil {
		log.Log.Warningf("Failed to parse TLS_CIPHER_SUITES: %v", err)
		return nil
	}
	return ids
}

func getTLSCurvePreferences() []tls.CurveID {
	env := os.Getenv("TLS_CURVE_PREFERENCES")
	if env == "" {
		return nil
	}
	var ids []tls.CurveID
	if err := json.Unmarshal([]byte(env), &ids); err != nil {
		log.Log.Warningf("Failed to parse TLS_CURVE_PREFERENCES: %v", err)
		return nil
	}
	return ids
}

func (s *exportServer) initHandler() {
	mux := http.NewServeMux()
	for _, component := range s.components {
		for _, route := range component.Routes() {
			log.Log.Infof("Handling path %s\n", route.Pattern)
			mux.Handle(route.Pattern, tokenChecker(s.TokenGetter, route.Handler))
		}
	}
	for _, vi := range s.Paths.Volumes {
		if hasPermissions := s.PermissionChecker(vi.Path); !hasPermissions {
			golog.Fatalf("unable to manipulate %s's contents, exiting", vi.Path)
		}
		for path, handler := range s.getHandlerMap(vi) {
			log.Log.Infof("Handling path %s\n", path)
			mux.Handle(path, tokenChecker(s.TokenGetter, handler))
		}
	}
	for _, bi := range s.Paths.Backups {
		log.Log.Infof("Handling backup path %s (Map) and %s (Data)\n", bi.MapURI, bi.DataURI)
		mux.Handle(bi.MapURI, tokenChecker(s.TokenGetter, s.backupMapHandler(bi)))
		mux.Handle(bi.DataURI, tokenChecker(s.TokenGetter, s.backupDataHandler(bi.Path)))
	}
	if s.Paths.VMURI != "" {
		mux.Handle(filepath.Join(internal, s.Paths.VMURI), tokenChecker(s.TokenGetter, s.VmHandler(s.Paths.Volumes, getInternalBasePath, getInternalCAConfigMap)))
		mux.Handle(filepath.Join(external, s.Paths.VMURI), tokenChecker(s.TokenGetter, s.VmHandler(s.Paths.Volumes, getExternalBasePath, getExternalCAConfigMap)))
	}
	if s.Paths.SecretURI != "" {
		mux.Handle(filepath.Join(internal, s.Paths.SecretURI), tokenChecker(s.TokenGetter, s.TokenSecretHandler(s.TokenGetter)))
		mux.Handle(filepath.Join(external, s.Paths.SecretURI), tokenChecker(s.TokenGetter, s.TokenSecretHandler(s.TokenGetter)))
	}
	if s.ociBuilder != nil && s.Paths.OCIURI != "" {
		mux.Handle(s.Paths.OCIURI, tokenChecker(s.TokenGetter, s.OCIHandler(s.ociBuilder)))
		s.readinessGates = append(s.readinessGates, func() (string, bool) {
			if !s.ociBuilder.Ready() {
				return "OCI digest computation in progress", false
			}
			return "", true
		})
	}
	if len(s.Paths.Backups) > 0 {
		s.readinessGates = append(s.readinessGates, func() (string, bool) {
			if err := s.nbdSource.Serving(nbdServingTimeout); err != nil {
				return fmt.Sprintf("Backup NBD server not serving: %v", err), false
			}
			return "", true
		})
	}

	mux.HandleFunc(export.ReadinessPath, s.readyHandler)

	s.handler = mux
}

func getInternalCAConfigMap() (*corev1.ConfigMap, error) {
	return getCAConfigMap(internalCaConfigMapPath)
}

func getExternalCAConfigMap() (*corev1.ConfigMap, error) {
	return getCAConfigMap(externalCaConfigMapPath)
}

func (s *exportServer) getHandlerMap(vi export.VolumeInfo) map[string]http.Handler {
	fi, err := os.Stat(vi.Path)
	if err != nil {
		log.Log.Reason(err).Errorf("error statting %s", vi.Path)
		return nil
	}

	var result = make(map[string]http.Handler)

	if vi.ArchiveURI != "" {
		result[vi.ArchiveURI] = s.ArchiveHandler(vi.Path)
	}

	if vi.DirURI != "" {
		result[vi.DirURI] = s.DirHandler(vi.DirURI, vi.Path)
	}

	p := vi.Path
	if fi.IsDir() {
		p = path.Join(p, "disk.img")
	}

	if vi.RawURI != "" {
		result[vi.RawURI] = s.FileHandler(p)
	}

	if vi.RawGzURI != "" {
		result[vi.RawGzURI] = s.GzipHandler(p)
	}

	return result
}

func (s *exportServer) Run(callerCtx context.Context) error {
	ctx, cancel := context.WithCancel(callerCtx)
	if !s.Deadline.IsZero() {
		log.Log.Infof("Deadline set to %s", s.Deadline)
		ctx, cancel = context.WithDeadline(ctx, s.Deadline)
	}
	defer cancel()

	if s.OfflineBackup {
		if s.isOfflinePush() {
			if err := s.runOfflinePush(ctx); err != nil {
				return err
			}
			log.Log.Info("Offline push backup completed")
			return nil
		}
		if err := s.startOfflineDataPlane(ctx); err != nil {
			return err
		}
		defer s.offline.stop()
	}

	s.initHandler()

	srv := s.buildServer(ctx)

	ch := make(chan error)

	go func() {
		err := srv.ListenAndServeTLS(s.CertFile, s.KeyFile)
		ch <- err
	}()

	if s.ociBuilder != nil {
		go func() {
			if err := s.ociBuilder.Prepare(ctx); err != nil {
				log.Log.Reason(err).Error("OCI Pass 1 failed")
			}
		}()
	}

	select {
	case err := <-ch:
		return err
	case <-ctx.Done():
		log.Log.Reason(context.Cause(ctx)).Info("Shutting down")
		err := srv.Shutdown(callerCtx)
		if callerCtx.Err() != nil {
			return srv.Close()
		}
		return err
	}
}

func (s *exportServer) buildServer(ctx context.Context) *http.Server {
	tlsConfig := &tls.Config{
		MinVersion:       s.TLSMinVersion,
		CipherSuites:     s.TLSCipherSuites,
		CurvePreferences: s.TLSCurvePreferences,
		NextProtos:       []string{"h2", "http/1.1"},
	}

	return &http.Server{
		Addr:      s.ListenAddr,
		Handler:   s.handler,
		TLSConfig: tlsConfig,
		BaseContext: func(_ net.Listener) context.Context {
			return ctx
		},
	}
}

func NewExportServer(config ExportServerConfig, components ...Component) (*exportServer, error) {
	es := &exportServer{
		ExportServerConfig: config,
		components:         components,
	}

	if es.NBDSocket != "" {
		es.nbdSource = nbdclient.NewNBDClient(es.NBDSocket)
	}

	if es.ArchiveHandler == nil {
		es.ArchiveHandler = archiveHandler
	}

	if es.DirHandler == nil {
		es.DirHandler = dirHandler
	}

	if es.FileHandler == nil {
		es.FileHandler = fileHandler
	}

	if es.GzipHandler == nil {
		es.GzipHandler = gzipHandler
	}

	if es.VmHandler == nil {
		es.VmHandler = vmHandler
	}

	if es.TokenSecretHandler == nil {
		es.TokenSecretHandler = secretHandler
	}

	if es.CommandRunner == nil {
		es.CommandRunner = runCommand
	}

	if es.TokenGetter == nil {
		es.TokenGetter = func() (string, error) {
			return getToken(es.TokenFile)
		}
	}

	if es.PermissionChecker == nil {
		es.PermissionChecker = checkVolumePermissions
	}

	if es.OCIHandler == nil {
		es.OCIHandler = ociHTTPHandler
	}

	if es.Paths != nil && es.Paths.OCIURI != "" {
		builder, err := newOCIBuilder(es.Paths)
		if err != nil {
			return nil, fmt.Errorf("failed to construct OCI builder: %w", err)
		}
		if builder != nil {
			es.ociBuilder = builder
		}
	}

	return es, nil
}

var getExpandedVM = func() *virtv1.VirtualMachine {
	f, err := os.Open(vmManifestPath)
	if err != nil {
		log.Log.Reason(err).Info("Unable to load VM manifest data")
		return nil
	}
	defer f.Close()
	fileinfo, err := f.Stat()
	if err != nil {
		log.Log.Reason(err).Info("Unable to load VM manifest data")
		return nil
	}
	buf := make([]byte, fileinfo.Size())
	_, err = f.Read(buf)
	if err != nil {
		log.Log.Reason(err).Info("Unable to load VM manifest data")
		return nil
	}

	vm := &virtv1.VirtualMachine{}
	if err := json.Unmarshal(buf, vm); err != nil {
		log.Log.Reason(err).Info("Unable to load VM manifest data")
		return nil
	}
	return vm
}

var getInternalBasePath = func() (string, error) {
	data, err := os.ReadFile(internalLinkPath)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

var getExportName = func() (string, error) {
	data, err := os.ReadFile(exportNamePath)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

var getExternalBasePath = func() (string, error) {
	data, err := os.ReadFile(externalLinkPath)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func GetTypeMetaString(gvk schema.GroupVersionKind) string {
	return fmt.Sprintf("apiVersion: %s\nkind: %s\n", gvk.GroupVersion().String(), gvk.Kind)
}

var getCAConfigMap = func(name string) (*corev1.ConfigMap, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fileinfo, err := f.Stat()
	if err != nil {
		return nil, err
	}
	buf := make([]byte, fileinfo.Size())
	_, err = f.Read(buf)
	if err != nil {
		return nil, err
	}

	cm := &corev1.ConfigMap{}
	if err := json.Unmarshal(buf, cm); err != nil {
		return nil, err
	}
	return cm, nil
}

var getCdiHeaderSecret = func(token, name string) *corev1.Secret {
	data := make(map[string]string)

	data["token"] = fmt.Sprintf("x-kubevirt-export-token:%s", token)
	return &corev1.Secret{
		Name:       name,
		StringData: data,
	}
}

var getDataVolumes = func(vm *virtv1.VirtualMachine) ([]*cdiv1.DataVolume, error) {
	res := make([]*cdiv1.DataVolume, 0)
	volumes, err := storageutils.GetVolumes(vm, nil)
	if err != nil {
		return nil, err
	}
	for _, volume := range volumes {
		name := ""
		if volume.DataVolume != nil {
			name = volume.DataVolume.Name
		} else if volume.PersistentVolumeClaim != nil {
			name = volume.PersistentVolumeClaim.ClaimName
		}
		if name == "" {
			continue
		}
		log.Log.V(1).Infof("Opening DV %s", filepath.Join(manifestCmBasePath, fmt.Sprintf("dv-%s", name)))
		f, err := os.Open(filepath.Join(manifestCmBasePath, fmt.Sprintf("dv-%s", name)))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				log.Log.V(1).Info("DV not found skipping")
				continue
			}
			return nil, err
		}
		defer f.Close()
		fileinfo, err := f.Stat()
		if err != nil {
			return nil, err
		}
		buf := make([]byte, fileinfo.Size())
		_, err = f.Read(buf)
		if err != nil {
			return nil, err
		}
		dv := &cdiv1.DataVolume{}
		if err := json.Unmarshal(buf, dv); err != nil {
			return nil, err
		}
		res = append(res, dv)
	}
	return res, nil
}

func getTokenQueryParam(r *http.Request) (token string) {
	q := r.URL.Query()
	if keys, ok := q[authHeader]; ok {
		token = keys[0]
		q.Del(authHeader)
		r.URL.RawQuery = q.Encode()
	}
	return
}

func getTokenHeader(r *http.Request) (token string) {
	if tok := r.Header.Get(authHeader); tok != "" {
		r.Header.Del(authHeader)
		token = tok
	}
	return
}

func tokenChecker(tokenGetter TokenGetterFunc, nextHandler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, err := tokenGetter()
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		for _, tok := range []string{getTokenQueryParam(r), getTokenHeader(r)} {
			if subtle.ConstantTimeCompare([]byte(tok), []byte(token)) == 1 {
				nextHandler.ServeHTTP(w, r)
				return
			}
		}
		w.WriteHeader(http.StatusUnauthorized)
	})
}

// exportSourceURL builds an in-cluster HTTPS URL for a volume. path.Join is
// required (not filepath.Join) so host:port plus an absolute /volumes/... URI
// stays a valid URL.
func exportSourceURL(host, uri string) string {
	return "https://" + path.Join(host, uri)
}

// exportedVolume returns the exported volume of a claim the VM references. The
// claim is not the exported one for VMSnapshot sources, which export restored
// claims, so the volume is found by the name of the VM volume referencing it.
func exportedVolume(vm *virtv1.VirtualMachine, vi []export.VolumeInfo, claimName string) *export.VolumeInfo {
	if vm.Spec.Template == nil {
		return nil
	}
	for _, volume := range vm.Spec.Template.Spec.Volumes {
		if (volume.DataVolume == nil || volume.DataVolume.Name != claimName) &&
			(volume.PersistentVolumeClaim == nil || volume.PersistentVolumeClaim.ClaimName != claimName) {
			continue
		}
		for i := range vi {
			if vi[i].VolumeName == volume.Name {
				return &vi[i]
			}
		}
	}
	return nil
}

func vmHandler(vi []export.VolumeInfo, getBasePath func() (string, error), getCmFunc func() (*corev1.ConfigMap, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		resources := make([]runtime.Object, 0)
		outputFunc := resourceToBytesJson
		contentType := req.Header.Get("Accept")
		if contentType == runtime.ContentTypeYAML {
			outputFunc = resourceToBytesYaml
		}
		exportName, err := getExportName()
		if err != nil {
			log.Log.Reason(err).Error("error reading export name")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		headerSecretName := getSecretTokenName(exportName)
		basePath, err := getBasePath()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				log.Log.Reason(err).Info("path not found")
				w.WriteHeader(http.StatusNotFound)
			} else {
				log.Log.Reason(err).Error("error reading path")
				w.WriteHeader(http.StatusInternalServerError)
			}
			return
		}
		certCm, error := getCmFunc()
		if error != nil {
			log.Log.Reason(err).Error("error reading ca configmap information")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		certCm.TypeMeta = metav1.TypeMeta{
			Kind:       "ConfigMap",
			APIVersion: "v1",
		}
		resources = append(resources, certCm)
		expandedVm := getExpandedVM()
		if expandedVm == nil {
			log.Log.Reason(err).Error("error getting VM definition")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		expandedVm.TypeMeta = metav1.TypeMeta{
			Kind:       virtv1.VirtualMachineGroupVersionKind.Kind,
			APIVersion: virtv1.VirtualMachineGroupVersionKind.GroupVersion().String(),
		}
		for i := range expandedVm.Spec.DataVolumeTemplates {
			dvTemplate := &expandedVm.Spec.DataVolumeTemplates[i]
			// Only templates of an exported volume were rewritten to an HTTP source.
			volume := exportedVolume(expandedVm, vi, dvTemplate.Name)
			if volume == nil {
				continue
			}
			dvTemplate.Spec.Source.HTTP.URL = exportSourceURL(basePath, volume.RawGzURI)
			dvTemplate.Spec.Source.HTTP.CertConfigMap = certCm.Name
			dvTemplate.Spec.Source.HTTP.SecretExtraHeaders = []string{headerSecretName}
		}
		resources = append(resources, expandedVm)
		datavolumes, err := getDataVolumes(expandedVm)
		if err != nil {
			log.Log.Reason(err).Error("error reading datavolumes information")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		for _, dv := range datavolumes {
			dv.TypeMeta = metav1.TypeMeta{
				Kind:       "DataVolume",
				APIVersion: "cdi.kubevirt.io/v1beta1",
			}
			if volume := exportedVolume(expandedVm, vi, dv.Name); volume != nil {
				dv.Spec.Source.HTTP.URL = exportSourceURL(basePath, volume.RawGzURI)
			}
			dv.Spec.Source.HTTP.CertConfigMap = certCm.Name
			dv.Spec.Source.HTTP.SecretExtraHeaders = []string{headerSecretName}
			resources = append(resources, dv)
		}
		data, err := outputFunc(resources)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		n, err := w.Write(data)
		if err != nil {
			log.Log.Reason(err).Error("error writing manifests")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		log.Log.Infof("Wrote %d bytes\n", n)
	})
}

func resourceToBytesJson(resources []runtime.Object) ([]byte, error) {
	list := corev1.List{
		Kind:       "List",
		APIVersion: "v1",
		ListMeta:   metav1.ListMeta{},
	}
	for _, resource := range resources {
		list.Items = append(list.Items, runtime.RawExtension{Object: resource})
	}
	resourceBytes, err := json.MarshalIndent(list, "", "    ")
	if err != nil {
		return nil, err
	}
	return resourceBytes, nil
}

func resourceToBytesYaml(resources []runtime.Object) ([]byte, error) {
	data := []byte{}
	for _, resource := range resources {
		resourceBytes, err := yaml.Marshal(resource)
		if err != nil {
			return nil, err
		}
		data = append(data, resourceBytes...)
		data = append(data, []byte("---\n")...)
	}
	return data, nil
}

func getToken(tokenFile string) (string, error) {
	content, err := os.ReadFile(tokenFile)
	if err != nil {
		return "", err
	}

	return string(content), nil
}

var getSecretTokenName = func(exportName string) string {
	return fmt.Sprintf("header-secret-%s", exportName)
}

func secretHandler(tokenGetter TokenGetterFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		resources := make([]runtime.Object, 0)
		outputFunc := resourceToBytesJson
		contentType := req.Header.Get("Accept")
		if contentType == runtime.ContentTypeYAML {
			outputFunc = resourceToBytesYaml
		}
		token, err := tokenGetter()
		if err != nil {
			log.Log.Reason(err).Error("error getting token")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		exportName, err := getExportName()
		if err != nil {
			log.Log.Reason(err).Error("error reading export name")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		headerSecretName := getSecretTokenName(exportName)
		secret := getCdiHeaderSecret(token, headerSecretName)
		secret.TypeMeta = metav1.TypeMeta{
			Kind:       "Secret",
			APIVersion: "v1",
		}
		resources = append(resources, secret)
		data, err := outputFunc(resources)
		if err != nil {
			log.Log.Reason(err).Errorf("error generating secret manifest")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		n, err := w.Write(data)
		if err != nil {
			log.Log.Reason(err).Error("error writing secret manifest")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		log.Log.Infof("Wrote %d bytes\n", n)
	})
}

func (s *exportServer) readyHandler(w http.ResponseWriter, r *http.Request) {
	for _, gate := range s.readinessGates {
		if reason, ready := gate(); !ready {
			http.Error(w, reason, http.StatusServiceUnavailable)
			return
		}
	}
	io.WriteString(w, "OK")
}

func (s *exportServer) backupMapHandler(backup export.BackupInfo) http.Handler {
	exportName := backup.Path
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		offset := uint64(0)
		length := uint64(0)
		pageSize := defaultMapPageSize
		query := req.URL.Query()

		if offsetStr := query.Get("offset"); offsetStr != "" {
			o, err := strconv.ParseUint(offsetStr, 10, 64)
			if err != nil {
				http.Error(w, fmt.Sprintf("invalid offset %q: %v", offsetStr, err), http.StatusBadRequest)
				return
			}
			offset = o
		}
		if lengthStr := query.Get("length"); lengthStr != "" {
			l, err := strconv.ParseUint(lengthStr, 10, 64)
			if err != nil {
				http.Error(w, fmt.Sprintf("invalid length %q: %v", lengthStr, err), http.StatusBadRequest)
				return
			}
			length = l
		}
		if pageSizeStr := query.Get("page_size"); pageSizeStr != "" {
			p, err := strconv.Atoi(pageSizeStr)
			if err != nil || p <= 0 {
				http.Error(w, fmt.Sprintf("invalid page_size %q", pageSizeStr), http.StatusBadRequest)
				return
			}
			pageSize = p
		}

		bitmapName := s.backupBitmapName(backup)

		streamCtx, streamCancel := context.WithCancel(req.Context())
		defer streamCancel()

		extents, nextOffsetPtr, err := collectMapPage(
			s.nbdSource.Map(streamCtx, exportName, bitmapName, offset, length), pageSize)
		if errors.Is(err, nbdclient.ErrNotServing) {
			log.Log.Reason(err).Error(backupSourceUnavailable)
			http.Error(w, backupSourceUnavailable, http.StatusServiceUnavailable)
			return
		}
		if err != nil {
			errMsg := fmt.Sprintf("Failed to collect map extents for export: %s", exportName)
			log.Log.Reason(err).Error(errMsg)
			http.Error(w, errMsg, http.StatusInternalServerError)
			return
		}

		page := export.ExportMapResponse{
			Extents:    extents,
			NextOffset: nextOffsetPtr,
		}

		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(page); err != nil {
			log.Log.Reason(err).Errorf("failed to encode map page for export %s", exportName)
		}
	})
}

func (s *exportServer) backupDataHandler(exportName string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		offset := uint64(0)
		length := uint64(0)

		query := req.URL.Query()
		if offsetStr := query.Get("offset"); offsetStr != "" {
			o, err := strconv.ParseUint(offsetStr, 10, 64)
			if err != nil {
				http.Error(w, fmt.Sprintf("invalid offset %q: %v", offsetStr, err), http.StatusBadRequest)
				return
			}
			offset = o
		}
		if lengthStr := query.Get("length"); lengthStr != "" {
			l, err := strconv.ParseUint(lengthStr, 10, 64)
			if err != nil {
				http.Error(w, fmt.Sprintf("invalid length %q: %v", lengthStr, err), http.StatusBadRequest)
				return
			}
			length = l
		}

		w.Header().Set("Content-Type", "application/octet-stream")
		err := s.nbdSource.Read(req.Context(), exportName, offset, length, flushWriter{w})
		if errors.Is(err, nbdclient.ErrNotServing) {
			log.Log.Reason(err).Error(backupSourceUnavailable)
			http.Error(w, backupSourceUnavailable, http.StatusServiceUnavailable)
			return
		}
		if err != nil {
			log.Log.Reason(err).Errorf("Failed to read export %s", exportName)
			panic(http.ErrAbortHandler)
		}
	})
}

func collectMapPage(extents iter.Seq2[nbdclient.Extent, error], pageSize int) ([]export.ExportMapExtent, *uint64, error) {
	var page []export.ExportMapExtent
	for extent, err := range extents {
		if err != nil {
			return nil, nil, err
		}
		if len(page) >= pageSize {
			return page, &extent.Offset, nil
		}
		page = append(page, export.ExportMapExtent{
			Offset:      extent.Offset,
			Length:      extent.Length,
			Type:        extent.Flags,
			Description: extent.Description,
		})
	}

	return page, nil, nil
}

// flushWriter pushes each read chunk to the client instead of letting it sit
// in the response buffer.
type flushWriter struct {
	w http.ResponseWriter
}

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if flusher, ok := f.w.(http.Flusher); ok {
		flusher.Flush()
	}
	return n, err
}
