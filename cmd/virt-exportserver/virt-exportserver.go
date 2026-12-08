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
	"crypto/tls"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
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

	if err := run(); err != nil {
		log.Log.Reason(err).Error("virt-exportserver failed")
		if werr := os.WriteFile(corev1.TerminationMessagePathDefault, []byte(err.Error()), terminationMessagePerm); werr != nil {
			log.Log.Reason(werr).Warning("failed to write termination log")
		}
		os.Exit(1)
	}
}

func run() error {
	if os.Getenv("OFFLINE_BACKUP_TYPE_PROBE") == "true" {
		log.Log.Info("Probing offline backup volume types")
		paths := export.CreateServerPaths(export.EnvironToMap())
		return exportServer.RunOfflineVolumeTypeProbe(paths, getBackupStatePath(), os.Getenv("BACKUP_BASE_CHECKPOINT"))
	}

	log.Log.Info("Starting export server")

	certFile, keyFile := getCert()
	config := exportServer.ExportServerConfig{
		CertFile:            certFile,
		KeyFile:             keyFile,
		Deadline:            getDeadline(),
		ListenAddr:          getListenAddr(),
		TokenFile:           getTokenFile(),
		Paths:               export.CreateServerPaths(export.EnvironToMap()),
		TLSMinVersion:       getTLSMinVersion(),
		TLSCipherSuites:     getTLSCipherSuites(),
		TLSCurvePreferences: getTLSCurvePreferences(),
	}
	if len(config.Paths.Backups) > 0 {
		config.BackupCheckpoint = getBackupCheckpoint()
		if os.Getenv("OFFLINE_BACKUP") == "true" {
			config.OfflineBackup = true
			config.BackupStatePath = getBackupStatePath()
			config.SocketDir = getSocketDir()
			config.BackupBaseCheckpoint = os.Getenv("BACKUP_BASE_CHECKPOINT")
			config.BackupTracked = os.Getenv("BACKUP_TRACKED") == "true"
			config.BackupKeepCheckpoints = getBackupKeepCheckpoints()
			config.BackupMode = os.Getenv("BACKUP_MODE")
			if config.BackupMode == string(backupv1.PushMode) {
				config.BackupTargetDir = getBackupTargetDir()
				config.BackupName = getBackupName()
			}
		} else {
			config.NBDSocket = getNBDSocket()
		}
	}
	server, err := exportServer.NewExportServer(config)
	if err != nil {
		return err
	}
	server.Run()
	return nil
}

func getTokenFile() string {
	tokenFile := os.Getenv("TOKEN_FILE")
	if tokenFile == "" {
		panic("no token file set")
	}
	return tokenFile
}

func getCert() (certFile, keyFile string) {
	certFile = os.Getenv("CERT_FILE")
	keyFile = os.Getenv("KEY_FILE")
	if certFile == "" || keyFile == "" {
		panic("TLS config incomplete")
	}
	return certFile, keyFile
}

func getListenAddr() string {
	addr := os.Getenv("LISTEN_ADDR")
	if addr != "" {
		return addr
	}
	return defaultListenAddr
}

func getDeadline() (result time.Time) {
	dl := os.Getenv("DEADLINE")
	if dl != "" {
		var err error
		result, err = time.Parse(time.RFC3339, dl)
		if err != nil {
			panic("Invalid Deadline")
		}
	}
	return result
}

func getNBDSocket() string {
	socket := os.Getenv("BACKUP_NBD_SOCKET")
	if socket == "" {
		panic("backup export but no NBD socket provided")
	}
	return socket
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

func getBackupStatePath() string {
	path := os.Getenv("BACKUP_STATE_PATH")
	if path == "" {
		panic("offline backup but no backup state path provided")
	}
	return path
}

func getSocketDir() string {
	dir := os.Getenv("SOCKET_DIR")
	if dir == "" {
		panic("offline backup but no socket dir provided")
	}
	return dir
}

func getBackupTargetDir() string {
	dir := os.Getenv("BACKUP_TARGET_DIR")
	if dir == "" {
		panic("offline push backup but no backup target dir provided")
	}
	return dir
}

func getBackupName() string {
	name := os.Getenv("BACKUP_NAME")
	if name == "" {
		panic("offline push backup but no backup name provided")
	}
	return name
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
