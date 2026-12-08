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
 * Copyright 2022 Red Hat, Inc.
 *
 */

package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"

	backupv1 "kubevirt.io/api/backup/v1beta1"
	"kubevirt.io/client-go/log"

	"kubevirt.io/kubevirt/pkg/storage/export/export"
	exportServer "kubevirt.io/kubevirt/pkg/storage/export/virt-exportserver"
)

const terminationMessagePerm = 0o600

var defaultListenAddr = fmt.Sprintf(":%d", export.ExportServerPort)

func main() {
	log.InitializeLogging("virt-exportserver-" + os.Getenv("POD_NAME"))

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	err := run(ctx)
	cancel()
	if err != nil {
		log.Log.Reason(err).Error("virt-exportserver failed")
		if werr := os.WriteFile(corev1.TerminationMessagePathDefault, []byte(err.Error()), terminationMessagePerm); werr != nil {
			log.Log.Reason(werr).Warning("failed to write termination log")
		}
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	var env envReader
	if os.Getenv("OFFLINE_BACKUP_TYPE_PROBE") == "true" {
		log.Log.Info("Probing offline backup volume types")
		paths := export.CreateServerPaths(export.EnvironToMap())
		statePath := env.required("BACKUP_STATE_PATH")
		if err := errors.Join(env.errs...); err != nil {
			return err
		}
		return exportServer.RunOfflineVolumeTypeProbe(ctx, paths, statePath, os.Getenv("BACKUP_BASE_CHECKPOINT"))
	}

	log.Log.Info("Starting export server")

	config := exportServer.ExportServerConfig{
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
	server, err := exportServer.NewExportServer(config)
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
