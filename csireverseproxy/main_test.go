/*
 Copyright © 2021-2025 Dell Inc. or its subsidiaries. All Rights Reserved.

 Licensed under the Apache License, Version 2.0 (the "License");
 you may not use this file except in compliance with the License.
 You may obtain a copy of the License at
      http://www.apache.org/licenses/LICENSE-2.0
 Unless required by applicable law or agreed to in writing, software
 distributed under the License is distributed on an "AS IS" BASIS,
 WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 See the License for the specific language governing permissions and
 limitations under the License.
*/

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/viper"

	"github.com/dell/csi-powermax/csireverseproxy/v2/pkg/common"
	"github.com/dell/csi-powermax/csireverseproxy/v2/pkg/config"
	"github.com/dell/csi-powermax/csireverseproxy/v2/pkg/k8smock"
	"github.com/dell/csi-powermax/csireverseproxy/v2/pkg/k8sutils"
	"github.com/dell/csi-powermax/csireverseproxy/v2/pkg/proxy"
	"github.com/dell/csi-powermax/csireverseproxy/v2/pkg/servermock"
	"github.com/dell/csi-powermax/csireverseproxy/v2/pkg/utils"
	"github.com/dell/csmlog"

	"github.com/kubernetes-csi/csi-lib-utils/leaderelection"
	"github.com/stretchr/testify/assert"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"

	"gopkg.in/yaml.v2"
)

type mockServer struct {
	server      *httptest.Server
	certificate *x509.Certificate
}

func (mock *mockServer) certPEMBytes() []byte {
	certPEM := new(bytes.Buffer)
	pem.Encode(certPEM, &pem.Block{
		Type:  "CERTIFICATE",
		Bytes: mock.certificate.Raw,
	})
	return certPEM.Bytes()
}

const (
	tmpSAConfigFile           = "sa-config-test-main.yaml"
	authenticationEndpoint    = "/univmax/authenticate"
	timeoutEndpoint           = "/univmax/timeout"
	defaultEndpoint           = "/univmax"
	primaryCertSecretName     = "cert-secret-4"
	backupCertSecretName      = "cert-secret-9" // #nosec G101
	proxySecretName           = "proxy-secret-1"
	proxySecretName2          = "proxy-secret-2"
	storageArrayID            = "000000000001"
	primaryPort               = "9104"
	backupPort                = "9109"
	skipPrimaryCertValidation = false
	skipBackupCertValidation  = false
	mgmtServerUsername        = "admin"
	mgmtServerPassword        = "password"
	paramsConfigMapFile       = "config-params.yaml"
)

var (
	proxyServer                         *Server
	primaryMockServer, backupMockServer *mockServer
	httpClient                          *http.Client
)

var (
	k8sUtils  *k8smock.MockUtils
	fileMutex = &sync.Mutex{}
)

func getAvailablePort() string {
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		return common.DefaultPort
	}
	defer l.Close()
	return strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
}

func startTestServer(config string) error {
	if proxyServer != nil {
		return nil
	}
	var err error
	k8sUtils = k8smock.Init()
	os.Setenv(common.EnvInClusterConfig, "true")
	port := getAvailablePort()
	serverOpts := getServerOpts()
	serverOpts.Port = port
	serverOpts.ConfigDir = common.TempConfigDir
	// Create test proxy config and start the server
	serverOpts.ConfigFileName = tmpSAConfigFile

	if config == "secret" {
		csmlog.Infof("Reverse proxy reading mounted secret")
		os.Setenv(common.EnvReverseProxyUseSecret, "true")
		os.Setenv(common.EnvSecretFilePath, common.TempConfigDir+"/"+tmpSAConfigFile)
		paramsPath, paramsErr := createTempParamsConfig(port)
		if paramsErr != nil {
			return paramsErr
		}
		os.Setenv(common.EnvPowermaxConfigPath, paramsPath)
		err = createTempSecret()
		if err != nil {
			return err
		}
	} else {
		csmlog.Infof("Reverse proxy reading mounted config map")
		os.Setenv(common.EnvReverseProxyUseSecret, "false")
		err := createTempConfig(port)
		if err != nil {
			return err
		}
	}
	_, err = k8sUtils.CreateNewCredentialSecret(proxySecretName)
	if err != nil {
		return err
	}

	_, err = k8sUtils.CreateNewCredentialSecret(proxySecretName2)
	if err != nil {
		return err
	}
	_, err = k8sUtils.CreateNewCredentialSecret(primaryCertSecretName)
	if err != nil {
		return err
	}
	_, err = k8sUtils.CreateNewCertSecret(primaryCertSecretName)
	if err != nil {
		return err
	}
	_, err = k8sUtils.CreateNewCertSecret(backupCertSecretName)
	if err != nil {
		return err
	}
	proxyServer, err = startServer(k8sUtils, serverOpts)
	if err == nil {
		csmlog.Infof("started revproxy server successfully on port %s", serverOpts.Port)
	}

	return err
}

func createTempParamsConfig(port string) (string, error) {
	paramsConfig, err := config.ReadParamsConfigMapFromPath(filepath.Join(common.TestConfigDir, paramsConfigMapFile), viper.New())
	if err != nil {
		return "", err
	}
	paramsConfig.Port = port
	outputPath := filepath.Join(common.TempConfigDir, paramsConfigMapFile)
	if err := writeYAMLConfig(paramsConfig, paramsConfigMapFile, common.TempConfigDir); err != nil {
		return "", err
	}
	return outputPath, nil
}

func getURL(port, path string) string {
	if path[0] != '/' {
		path = "/" + path
	}
	return fmt.Sprintf("https://127.0.0.1:%s%s", port, path)
}

func getHTTPClient() *http.Client {
	if httpClient != nil {
		return httpClient
	}
	tlsConfig := tls.Config{
		InsecureSkipVerify: true, // #nosec G402
	}
	tr := &http.Transport{
		TLSClientConfig:     &tlsConfig,
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 50,
	}
	httpClient = &http.Client{Transport: tr}
	return httpClient
}

func createMockServer(port string) (*mockServer, error) {
	handler := servermock.GetHandler()
	testServer := httptest.NewUnstartedServer(handler)
	testServer.Listener.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		return nil, err
	}
	testServer.Listener = listener
	testServer.StartTLS()
	certificate := testServer.Certificate()
	return &mockServer{
		server:      testServer,
		certificate: certificate,
	}, nil
}

func doHTTPRequest(port, path string) (string, error) {
	client := getHTTPClient()
	req, err := http.NewRequest("GET", getURL(port, path), nil)
	if err != nil {
		return "", err
	}
	creds := common.Credentials{
		UserName: "test-username",
		Password: "test-password",
	}
	req.Header.Set("Authorization", utils.BasicAuth(creds))

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return string(body), nil
}

func runRequestLoop(count int, duration time.Duration, port, path string) error {
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(_ int) {
			defer wg.Done()
			_, err := doHTTPRequest(port, path)
			if err != nil {
				csmlog.Error(err.Error())
			}
		}(i)
	}
	wg.Wait()
	time.Sleep(duration)
	_, err := doHTTPRequest(port, path)
	if err != nil {
		csmlog.Error(err.Error())
	}
	return nil
}

func stopServers() {
	if primaryMockServer != nil {
		primaryMockServer.server.Close()
	}
	if backupMockServer != nil {
		backupMockServer.server.Close()
	}
	if proxyServer != nil {
		proxyServer.SigChan <- syscall.SIGHUP
		proxyServer = nil
	}
}

func readYAMLConfig(filename, fileDir string) (config.ProxyConfigMap, error) {
	fileMutex.Lock()
	defer fileMutex.Unlock()
	configmap := config.ProxyConfigMap{}
	file := filepath.Join(fileDir, filename)
	yamlFile, err := os.ReadFile(file)
	if err != nil {
		csmlog.Infof("Failed to read config file: %v", err)
		return configmap, err
	}
	err = yaml.Unmarshal(yamlFile, &configmap)
	if err != nil {
		return configmap, err
	}
	return configmap, nil
}

func readYAMLConfigParams(filename, fileDir string) (config.ParamsConfigMap, error) {
	fileMutex.Lock()
	defer fileMutex.Unlock()
	configmap := config.ParamsConfigMap{}
	file := filepath.Join(fileDir, filename)
	yamlFile, err := os.ReadFile(file)
	if err != nil {
		return configmap, err
	}
	err = yaml.Unmarshal(yamlFile, &configmap)
	if err != nil {
		return configmap, err
	}
	return configmap, nil
}

func readYAMLSecret(filename, fileDir string) (config.ProxySecret, error) {
	fileMutex.Lock()
	defer fileMutex.Unlock()
	secret := config.ProxySecret{}
	file := filepath.Join(fileDir, filename)
	yamlFile, err := os.ReadFile(file)
	if err != nil {
		return secret, err
	}
	err = yaml.Unmarshal(yamlFile, &secret)
	if err != nil {
		return secret, err
	}
	return secret, nil
}

func writeYAMLConfig(val interface{}, fileName, fileDir string) error {
	fileMutex.Lock()
	defer fileMutex.Unlock()
	file, err := yaml.Marshal(&val)
	if err != nil {
		return err
	}
	// Create directory if it doesn't exist
	err = os.MkdirAll(fileDir, 0o777)
	if err != nil {
		return err
	}
	filepath := filepath.Join(fileDir, fileName)
	return os.WriteFile(filepath, file, 0o777)
}

func createTempConfig(port string) error {
	proxyConfigMap, err := readYAMLConfig(common.TestConfigFileName, common.TestConfigDir)
	if err != nil {
		csmlog.Fatalf("Failed to read sample config file. (%s)", err.Error())
		return err
	}

	proxyConfigMap.Port = port
	// Create a ManagementServerConfig
	tempMgmtServerConfig := createTempManagementServers()
	proxyConfigMap.Config.ManagementServerConfig = tempMgmtServerConfig
	// Create a StorageArrayConfig
	tempStorageArrayConfig := createTempStorageArrays()
	proxyConfigMap.Config.StorageArrayConfig = tempStorageArrayConfig
	err = writeYAMLConfig(proxyConfigMap, tmpSAConfigFile, common.TempConfigDir)
	if err != nil {
		csmlog.Fatalf("Failed to create a temporary config file. (%s)", err.Error())
	}
	return err
}

func createTempSecret() error {
	proxySecret, err := readYAMLSecret(common.TestSecretFileName, common.TestConfigDir)
	if err != nil {
		csmlog.Fatalf("Failed to read secret (%s)", err.Error())
		return err
	}

	// Create a ManagementServerConfig
	tempMgmtServerConfig := createTempManagementServers()
	proxySecret.ManagementServerConfig = tempMgmtServerConfig
	// Create a StorageArrayConfig
	tempStorageArrayConfig := createTempStorageArrays()
	proxySecret.StorageArrayConfig = tempStorageArrayConfig
	err = writeYAMLConfig(proxySecret, tmpSAConfigFile, common.TempConfigDir)
	if err != nil {
		csmlog.Fatalf("Failed to create a temporary config file. (%s)", err.Error())
	}
	return err
}

func createTempStorageArrays() []config.StorageArrayConfig {
	tempStorageArrayConfig := []config.StorageArrayConfig{
		{
			PrimaryEndpoint:        getURL(primaryPort, "/"),
			BackupEndpoint:         getURL(backupPort, "/"),
			StorageArrayID:         storageArrayID,
			ProxyCredentialSecrets: []string{proxySecretName},
		},
	}

	if getEnv(common.EnvReverseProxyUseSecret, "false") == "false" {
		for i := 0; i < len(tempStorageArrayConfig); i++ {
			tempStorageArrayConfig[i].ProxyCredentialSecrets = []string{proxySecretName}
		}
	}
	return tempStorageArrayConfig
}

func createTempManagementServers() []config.ManagementServerConfig {
	// Create a primary management server
	primaryMgmntServer := config.ManagementServerConfig{
		Endpoint:                  getURL(primaryPort, "/"),
		SkipCertificateValidation: skipPrimaryCertValidation,
	}

	if os.Getenv(common.EnvReverseProxyUseSecret) == "true" {
		primaryMgmntServer.SkipCertificateValidation = true
	}
	primaryMgmntServer.CertSecret = primaryCertSecretName

	// Create a backup management server
	backupMgmntServer := config.ManagementServerConfig{
		Endpoint:                  getURL(backupPort, "/"),
		SkipCertificateValidation: skipBackupCertValidation,
	}

	if os.Getenv(common.EnvReverseProxyUseSecret) == "true" {
		backupMgmntServer.SkipCertificateValidation = true
	}
	backupMgmntServer.CertSecret = backupCertSecretName

	if getEnv(common.EnvReverseProxyUseSecret, "false") == "true" {
		primaryMgmntServer.Username = mgmtServerUsername
		primaryMgmntServer.Password = mgmtServerPassword
		backupMgmntServer.Username = mgmtServerUsername
		backupMgmntServer.Password = mgmtServerPassword
	} else {
		primaryMgmntServer.ArrayCredentialSecret = proxySecretName
		backupMgmntServer.ArrayCredentialSecret = proxySecretName
	}

	tempMgmtServerConfig := []config.ManagementServerConfig{primaryMgmntServer, backupMgmntServer}
	return tempMgmtServerConfig
}

// Initializes test setup, sets up managements server, and starts proxy server.
func InitializeSetup(config string) {
	var err error

	// Start the mock server
	csmlog.Info("Creating primary mock server...")
	primaryMockServer, err = createMockServer(primaryPort)
	if err != nil {
		csmlog.Fatalf("Failed to create primary mock server. (%s)", err.Error())
		os.Exit(1)
	}
	csmlog.Infof("Primary mock server listening on %s", primaryMockServer.server.URL)
	csmlog.Info("Creating backup mock server...")
	backupMockServer, err = createMockServer(backupPort)
	if err != nil {
		csmlog.Fatalf("Failed to create backup mock server. (%s)", err.Error())
		stopServers()
		os.Exit(1)
	}
	csmlog.Infof("Backup mock server listening on %s", backupMockServer.server.URL)
	// Start proxy server and other services
	csmlog.Info("Starting proxy server...")
	err = startTestServer(config)
	if err != nil {
		csmlog.Fatalf("Failed to start proxy server. (%s)", err.Error())
		stopServers()
		os.Exit(1)
	}

	err = serverReady()
	if err != nil {
		csmlog.Fatalf("Failed to start proxy server. (%s)", err.Error())
		stopServers()
		os.Exit(1)
	}
	csmlog.Info("Proxy server started successfully")
}

func TearDownSetup() {
	csmlog.Info("Stopping the mock and proxy servers")
	stopServers()
	csmlog.Info("Removing the certs, temp files")
	err := utils.RemoveTempFiles()
	if err != nil {
		csmlog.Fatal(err.Error())
		os.Exit(1)
	}
	csmlog.Info("Proxy and mock servers stopped successfully")
	time.Sleep(5 * time.Second)
}

func TestMultipleRuns(t *testing.T) {
	// Remove any files left over from previous runs to ensure clean run
	TearDownSetup()
	// Run the tests multiple times with different configurations (secret or configmap)
	t.Run("TestSecretCase", func(t *testing.T) {
		csmlog.Infof("#### Running tests with secret ####")
		os.Setenv(common.EnvReverseProxyUseSecret, "true")
		InitializeSetup("secret")
		defer TearDownSetup()

		// Run tests
		SAHTTPRequestTest(t)
		ServerSAEventHandlerTest(t)
		SecretConfigChangeTest(t)
		ConfigMapParamsConfigChangeTest(t)
		ConfigMapEventHandlerTest(t)
		ConfigMapConfigChangeTest(t)
		csmlog.Infof("#### END Running tests with secret ####")
	})

	t.Run("TestConfigMapCase", func(t *testing.T) {
		csmlog.Infof("#### Running tests with configmap ####")
		InitializeSetup("configmap")
		defer TearDownSetup()
		os.Setenv(common.EnvReverseProxyUseSecret, "false")

		// Run tests
		SAHTTPRequestTest(t)
		ServerSAEventHandlerTest(t)
		SecretConfigChangeTest(t)
		ConfigMapParamsConfigChangeTest(t)
		ConfigMapEventHandlerTest(t)
		ConfigMapConfigChangeTest(t)
		csmlog.Infof("#### END Running tests with configmap ####")
	})
}

func serverReady() error {
	client := getHTTPClient()

	url := getURL(proxyServer.Port, "/")
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	responseCh := make(chan *http.Response)
	errorCh := make(chan error)

	go func() {
		resp, err := client.Get(url)
		if err != nil {
			errorCh <- err
			return
		}
		responseCh <- resp
	}()

	select {
	case resp := <-responseCh:
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			// server is ready to accept requests
			return nil
		}
	case err := <-errorCh:
		fmt.Println("Error:", err)
	case <-time.After(time.Second * 10):
		return errors.New("timeout: server is not ready to accept requests")
	}
	return nil
}

func TestServerStart(t *testing.T) {
	config := "configmap"
	if os.Getenv(common.EnvReverseProxyUseSecret) == "true" {
		config = "secret"
	}

	err := startTestServer(config)
	if err != nil {
		t.Error(err.Error())
	}
}

// Tests the server SA event handler, needs a running server.
// For tests marked as needs a running server, the following can be used to make them run independently
// 1. Rename the test function name to begin with Test
// 2. call InitializeSetup with the parameter "secret" or "configmap"
// 3. call TearDownSetup at the end (or defer)

func ServerSAEventHandlerTest(t *testing.T) {
	csmlog.Infof("Start ServerSAEventHandlerTest")
	if os.Getenv(common.EnvReverseProxyUseSecret) == "true" {
		return
	}

	oldProxySecret := proxyServer.Config().GetStorageArray(storageArrayID)[0].ProxyCredentialSecrets[proxySecretName]
	newSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      proxySecretName,
			Namespace: common.DefaultNameSpace,
		},
		Data: map[string][]byte{
			"username": []byte("username"),
			"password": []byte("password"),
		},
		Type: "Generic",
	}
	proxyServer.EventHandler(k8sUtils, newSecret)
	newProxySecret := proxyServer.Config().GetStorageArray(storageArrayID)[0].ProxyCredentialSecrets[proxySecretName]
	if reflect.DeepEqual(oldProxySecret, newProxySecret) {
		t.Errorf("cert file should change after update")
	} else {
		fmt.Println("Secret Updated Successfully")
	}
	newSecret = &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      proxySecretName,
			Namespace: common.DefaultNameSpace,
		},
		Data: map[string][]byte{
			"username": []byte("test-username"),
			"password": []byte("test-password"),
		},
		Type: "Generic",
	}
	proxyServer.EventHandler(k8sUtils, newSecret)
	oldProxySecret = proxyServer.Config().GetStorageArray(storageArrayID)[0].ProxyCredentialSecrets[proxySecretName]
	if reflect.DeepEqual(oldProxySecret, newProxySecret) {
		t.Errorf("cert file should change after update")
	} else {
		fmt.Println("Secret Reverted Successfully")
	}

	csmlog.Infof("End ServerSAEventHandlerTest")
}

// Tests the params configmap handler of reverseproxy, needs a running server
func ConfigMapParamsConfigChangeTest(t *testing.T) {
	csmlog.Infof("Start ConfigMapParamsConfigChangeTest")
	defer csmlog.Infof("End ConfigMapParamsConfigChangeTest")

	if os.Getenv(common.EnvReverseProxyUseSecret) == "false" {
		csmlog.Infof("ConfigMapParamsConfigChangeTest: Skipping test for config map case")
		return
	}
	type tests struct {
		name       string
		secretName string
		modifyFunc func()
		expectErr  bool
		want       string
	}
	tc := []tests{
		{
			name:       "ConfigMapParamsConfigChange : Success case update log level and format",
			secretName: "proxy-secret-1",
			modifyFunc: func() {
				// read existing configmap
				paramsConfig, err := readYAMLConfigParams(paramsConfigMapFile, common.TestConfigDir)
				if err != nil {
					t.Error("Failed to read config")
					return
				}

				paramsConfig.LogFormat = "json"
				paramsConfig.LogLevel = "debug"

				err = writeYAMLConfig(paramsConfig, paramsConfigMapFile, common.TestConfigDir)
				if err != nil {
					t.Errorf("Failed to update config map params file. (%s)", err.Error())
				}
				// sleep for 1 seconds to allow the configmap to be updated
				time.Sleep(1 * time.Second)
			},
			expectErr: false,
			want:      "json",
		},
	}
	for _, tt := range tc {
		t.Run(tt.name, func(_ *testing.T) {
			tt.modifyFunc()
		})
	}
}

// Tests the configmap config change, needs a running server
func ConfigMapConfigChangeTest(t *testing.T) {
	csmlog.Infof("Start ConfigMapConfigChangeTest")
	defer csmlog.Infof("End ConfigMapConfigChangeTest")

	if os.Getenv(common.EnvReverseProxyUseSecret) == "true" {
		csmlog.Infof("ConfigMapConfigChangeTest: Skipping test for secret case")
		return
	}

	type tests struct {
		name       string
		secretName string
		modifyFunc func(s tests)
		expectFunc func() (string, error)
		expectErr  bool
		want       string
	}
	tc := []tests{
		{
			name:       "ConfigMapConfigChange-update credential secret with a new secret",
			secretName: "new-proxy-secret-1",
			modifyFunc: func(s tests) { // revive:disable-line:unused-parameter
				secret, err := k8sUtils.CreateNewCredentialSecret(s.secretName)
				if err != nil {
					t.Errorf("Failed to create new secret. (%s)", err.Error())
					return
				}

				// read configmap, then update to point to new secret (this does need a valid secret, hence the creation prior)
				configmap, err := readYAMLConfig(tmpSAConfigFile, common.TempConfigDir)
				if err != nil {
					t.Error("Failed to read config in modifyFunc")
					return
				}

				configmap.Config.ManagementServerConfig[0].ArrayCredentialSecret = secret.Name
				err = writeYAMLConfig(configmap, tmpSAConfigFile, common.TempConfigDir)
				if err != nil {
					t.Errorf("Failed to update config map params file. (%s)", err.Error())
				}
				time.Sleep(5 * time.Second)
			},
			expectFunc: func() (string, error) {
				t.Logf("Reading updated config map and returning results")
				return proxyServer.Config().GetManagementServers()[0].CredentialSecret, nil
			},
			expectErr: false,
			want:      "new-proxy-secret-1",
		},
	}

	for _, tt := range tc {
		t.Run(tt.name, func(_ *testing.T) {
			tt.modifyFunc(tt)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			for {
				select {
				case <-ctx.Done():
					t.Errorf("timed out waiting for want: %s", tt.want)
					return
				default:
				}

				got, err := tt.expectFunc()
				if tt.expectErr != (err != nil) {
					t.Logf("got: %v, want: %v", err, tt.expectErr)
					continue
				}
				if got != tt.want {
					t.Logf("got: %v, want: %v", got, tt.want)
					continue
				}
				break
			}
		})
	}
}

// Tests the secret on config change functionality, needs a running server
func SecretConfigChangeTest(t *testing.T) {
	csmlog.Infof("Start SecretConfigChangeTest")
	defer csmlog.Infof("End SecretConfigChangeTest")

	if os.Getenv(common.EnvReverseProxyUseSecret) == "false" {
		csmlog.Infof("SecretConfigChangeTest: Skipping test for config map case")
		return
	}

	type tests struct {
		name       string
		modifyFunc func(s tests)
		expectFunc func() (string, error)
		afterFunc  func()
		expectErr  bool
		want       string
	}
	tc := []tests{
		{
			name: "SecretConfigChange-update management server with new username",
			modifyFunc: func(_ tests) {
				configSecret, err := readYAMLSecret(tmpSAConfigFile, common.TempConfigDir)
				if err != nil {
					t.Error("Failed to read config")
					return
				}

				// change something on the secret, ex. username, to trigger a config change event
				configSecret.ManagementServerConfig[0].Username = "mock-username"
				err = writeYAMLConfig(configSecret, tmpSAConfigFile, common.TempConfigDir)
				if err != nil {
					t.Errorf("Failed to update config map params file. (%s)", err.Error())
				}
				time.Sleep(1 * time.Second)
			},
			afterFunc: func() {
				configSecret, err := readYAMLSecret(tmpSAConfigFile, common.TempConfigDir)
				if err != nil {
					t.Errorf("Failed to read config: %v", err)
					return
				}

				configSecret.ManagementServerConfig[0].Username = "test-username"
				err = writeYAMLConfig(configSecret, tmpSAConfigFile, common.TempConfigDir)
				if err != nil {
					t.Errorf("Failed to update config map params file. (%s)", err.Error())
				}
				time.Sleep(1 * time.Second)
			},
			expectFunc: func() (string, error) {
				t.Logf("Reading updated config map and returning results")
				return proxyServer.Config().GetManagementServers()[0].Username, nil
			},
			expectErr: false,
			want:      "mock-username",
		},
	}

	for _, tt := range tc {
		t.Run(tt.name, func(_ *testing.T) {
			tt.modifyFunc(tt)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			for {
				select {
				case <-ctx.Done():
					t.Errorf("timed out waiting for want: %s", tt.want)
					return
				default:
				}

				got, err := tt.expectFunc()
				if tt.expectErr != (err != nil) {
					t.Logf("got: %v, want: %v", err, tt.expectErr)
					continue
				}
				if got != tt.want {
					t.Logf("got: %v, want: %v", got, tt.want)
					continue
				}
				break
			}
			tt.afterFunc()
		})
	}
}

// update the secret in the config map case, this triggers the event handler to be called
// event handler does not return anything.ideal way to check is to fetch the config after,
// and check if the config is updated.
func ConfigMapEventHandlerTest(t *testing.T) {
	csmlog.Infof("Start ConfigMapEventHandlerTest")
	defer csmlog.Infof("End ConfigEventMapHandlerTest")

	if os.Getenv(common.EnvReverseProxyUseSecret) == "true" {
		csmlog.Infof("ConfigMapEventHandlerTest: Skipping test for secret case")
		return
	}

	type tests struct {
		name          string
		secretName    string
		getSecretFunc func(s tests) *corev1.Secret
		afterFunc     func()
	}
	tc := []tests{
		{
			name:       "ConfigMapEventHandler-update existing credential secret",
			secretName: "proxy-secret-1",
			getSecretFunc: func(s tests) *corev1.Secret {
				secret, err := k8sUtils.GetSecretFromSecretName(s.secretName)
				if err != nil {
					t.Errorf("Failed to create new secret. (%s)", err.Error())
					return nil
				}

				secret.Data["username"] = []byte("mock-username")
				secret.Data["password"] = []byte("mock-password")
				testsecret, _ := k8sUtils.UpdateSecret(secret)
				return testsecret
			},
			afterFunc: func() {},
		},
		{
			name:       "ConfigMapEventHandler-update existing cert secret",
			secretName: "cert-secret-4",
			getSecretFunc: func(s tests) *corev1.Secret {
				certSecret, err := k8sUtils.GetSecretFromSecretName(s.secretName)
				if err != nil {
					t.Errorf("Failed to create new secret. (%s)", err.Error())
					return nil
				}

				certSecret.Data["cert"] = []byte("mock-cert")
				testSecret, _ := k8sUtils.UpdateSecret(certSecret)
				return testSecret
			},
			afterFunc: func() {},
		},
		{
			name:       "ConfigMapEventHandler-set mounted secret to true",
			secretName: "cert-secret-4",
			getSecretFunc: func(_ tests) *corev1.Secret {
				os.Setenv(common.EnvReverseProxyUseSecret, "true")
				return nil
			},
			afterFunc: func() { os.Setenv(common.EnvReverseProxyUseSecret, "false") },
		},
	}

	for _, tt := range tc {
		t.Run(tt.name, func(_ *testing.T) {
			proxyServer.EventHandler(k8sUtils, tt.getSecretFunc(tt))
			tt.afterFunc()
		})
	}
}

// Tests the http request, needs a running server
func SAHTTPRequestTest(t *testing.T) {
	csmlog.Infof("Start SAHTTPRequestTest")
	defer csmlog.Infof("End SAHTTPRequestTest")

	// Wait for server to be ready with retry mechanism
	maxRetries := 10
	retryInterval := 1 * time.Second

	// make a request for version
	path := utils.Prefix + "/version"
	var resp string
	var err error
	for i := 0; i < maxRetries; i++ {
		resp, err = doHTTPRequest(proxyServer.Port, path)
		if err == nil {
			break
		}
		if i < maxRetries-1 {
			csmlog.Infof("Retry %d/%d: waiting for server to be ready", i+1, maxRetries)
			time.Sleep(retryInterval)
		}
	}
	if err != nil {
		t.Errorf("Failed after %d retries: %s", maxRetries, err.Error())
		return
	}
	fmt.Printf("RESPONSE_BODY: %s\n", resp)

	// make a request for symmterix
	path = utils.Prefix + "/91/system/symmetrix"
	resp, err = doHTTPRequest(proxyServer.Port, path)
	if err != nil {
		t.Error(err.Error())
		return
	}
	fmt.Printf("RESPONSE_BODY: %s\n", resp)

	// make a request for capabilities
	path = utils.Prefix + "/91/replication/capabilities/symmetrix"
	resp, err = doHTTPRequest(proxyServer.Port, path)
	if err != nil {
		t.Error(err.Error())
		return
	}
	fmt.Printf("RESPONSE_BODY: %s\n", resp)

	// make a request to endpoint for ServeReverseProxy
	path = utils.Prefix + "/91/sloprovisioning/symmetrix/" + storageArrayID
	resp, err = doHTTPRequest(proxyServer.Port, path)
	if err != nil {
		t.Error(err.Error())
		return
	}
	fmt.Printf("RESPONSE_BODY: %s\n", resp)

	// make a request to ServeVolume
	path = utils.Prefix + "/91/sloprovisioning/symmetrix/" + storageArrayID + "/volume"
	resp, err = doHTTPRequest(proxyServer.Port, path)
	if err != nil {
		t.Error(err.Error())
		return
	}
	fmt.Printf("RESPONSE_BODY: %s\n", resp)

	// make a request to ServeIterator
	id := "00000000-1111-2abc-def3-44gh55ij66kl_0"
	path = utils.Prefix + "/common/Iterator/" + id + "/page"
	resp, err = doHTTPRequest(proxyServer.Port, path)
	if err != nil {
		t.Error(err.Error())
		return
	}
	fmt.Printf("RESPONSE_BODY: %s\n", resp)

	// make a request for performance
	path = utils.Prefix + "/performance/Array/keys"
	resp, err = doHTTPRequest(proxyServer.Port, path)
	if err != nil {
		t.Error(err.Error())
		return
	}
	fmt.Printf("RESPONSE_BODY: %s\n", resp)

	path = utils.PrivatePrefix + "/91/sloprovisioning/symmetrix/" + storageArrayID
	resp, err = doHTTPRequest(proxyServer.Port, path)
	csmlog.Info("test info is there")
	if err != nil {
		t.Error(err.Error())
		return
	}
	fmt.Printf("RESPONSE_BODY: %s\n", resp)
}

func TestGetServerOptsMetricsEnabled(t *testing.T) {
	tests := []struct {
		name           string
		metricsEnabled string
		expectEnabled  bool
	}{
		{
			name:           "Metrics enabled via X_CSI_METRICS_ENABLED",
			metricsEnabled: "true",
			expectEnabled:  true,
		},
		{
			name:           "Metrics disabled",
			metricsEnabled: "false",
			expectEnabled:  false,
		},
		{
			name:           "Metrics not set",
			metricsEnabled: "",
			expectEnabled:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(_ *testing.T) {
			t.Setenv(common.EnvMetricsEnabled, tt.metricsEnabled)

			opts := getServerOpts()
			assert.Equal(t, tt.expectEnabled, opts.MetricsEnabled)
		})
	}
}

func TestConfigChangeParamsConfigMap(t *testing.T) {
	k8sUtils := k8smock.Init()
	v := viper.New()
	v.Set("logFormat", "json")
	v.Set("logLevel", "debug")
	v.Set("port", "8080")

	proxyConfig := config.ProxyConfig{
		Port: "8080",
	}
	proxy, err := proxy.NewProxy(proxyConfig)
	if err != nil {
		t.Fatalf("Failed to create proxy: %v", err)
	}

	server := &Server{
		config: &proxyConfig,
		Proxy:  proxy,
	}
	// This should not panic
	assert.NotPanics(t, func() {
		server.configChangeParamsConfigMap(k8sUtils, v)
	})
}

func TestMainFunc(t *testing.T) {
	defaultRunFunc := runFunc
	defaultGetKubeClientSetFunc := k8sInitFunc
	defaultRunLeaderElectionFunc := runWithLeaderElectionFunc
	defaultStartServerFunc := startServerFunc

	afterEach := func() {
		runFunc = defaultRunFunc
		k8sInitFunc = defaultGetKubeClientSetFunc
		runWithLeaderElectionFunc = defaultRunLeaderElectionFunc
		startServerFunc = defaultStartServerFunc
	}

	runningCh := make(chan string)
	tests := []struct {
		name    string
		setup   func()
		want    string
		wantErr bool
		errMsg  string
	}{
		{
			name: "execute main without leader election k8s init func failure",
			setup: func() {
				t.Setenv(common.EnvIsLeaderElectionEnabled, "false")
				k8sInitFunc = func(_ string, _ string, _ bool, _ time.Duration, _ *k8sutils.KubernetesClient) (*k8sutils.K8sUtils, error) {
					// must defer writing to the channel so all goroutines can finish running,
					// avoiding data races triggered by resetting the default func vars in the afterEach() func.
					defer func() { runningCh <- "not running" }()

					return nil, errors.New("error, k8s init failed")
				}
			},
			want:    "not running",
			wantErr: true,
			errMsg:  "should not be running",
		},
		{
			name: "execute main() with leader election failure",
			setup: func() {
				t.Setenv(common.EnvIsLeaderElectionEnabled, "true")
				t.Setenv(common.EnvWatchNameSpace, common.DefaultNameSpace)

				startServerFunc = func(_ k8sutils.UtilsInterface, opts ServerOpts) (*Server, error) {
					return &Server{
						Opts: opts,
					}, nil
				}

				k8sInitFunc = func(_ string, _ string, _ bool, _ time.Duration, _ *k8sutils.KubernetesClient) (*k8sutils.K8sUtils, error) {
					return &k8sutils.K8sUtils{
						KubernetesClient: k8sutils.KubernetesClient{
							Clientset: fake.NewSimpleClientset(),
						},
					}, nil
				}

				runWithLeaderElectionFunc = func(_ *k8sutils.KubernetesClient) (err error) {
					// must defer writing to the channel so all goroutines can finish running,
					// avoiding data races triggered by resetting the default func vars in the afterEach() func.
					defer func() { runningCh <- "not running" }()

					ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
					defer cancel()

					// Simulate leader election failure by setting lease duration > renew
					lei := leaderelection.NewLeaderElection(fake.NewSimpleClientset(), "csi-powermax-reverse-proxy-dellemc-com", runFunc)
					lei.WithRenewDeadline(10 * time.Second)
					lei.WithLeaseDuration(5 * time.Second)
					lei.WithContext(ctx)
					lei.WithNamespace(getEnv(common.EnvWatchNameSpace, common.DefaultNameSpace))

					// leader election Run() panics on failure, catch the panic and return an error
					defer func() {
						if r := recover(); r != nil {
							csmlog.Errorf("Leader election panicked: %v", r)
							err = fmt.Errorf("%v, leader election failed due to panic: %v", err, r)
						}
					}()

					err = lei.Run()
					if err != nil {
						t.Errorf("leader election failed as expected")
					} else {
						t.Errorf("expected leader election failure but got none")
					}
					return err
				}
			},
			want:    "not running",
			wantErr: true,
			errMsg:  "should not be running",
		},
		{
			name: "execute main() with leader election k8s init func failure",
			setup: func() {
				t.Setenv(common.EnvIsLeaderElectionEnabled, "true")
				t.Setenv(common.EnvWatchNameSpace, common.DefaultNameSpace)

				startServerFunc = func(_ k8sutils.UtilsInterface, opts ServerOpts) (*Server, error) {
					return &Server{
						Opts: opts,
					}, nil
				}

				k8sInitFunc = func(_ string, _ string, _ bool, _ time.Duration, _ *k8sutils.KubernetesClient) (*k8sutils.K8sUtils, error) {
					// must defer writing to the channel so all goroutines can finish running,
					// avoiding data races triggered by resetting the default func vars in the afterEach() func.
					defer func() { runningCh <- "not running" }()

					return nil, errors.New("error, k8s init failed")
				}
			},
			want:    "not running",
			wantErr: true,
			errMsg:  "should not be running",
		},
		{
			name: "execute main() without leader election",
			setup: func() {
				t.Setenv(common.EnvIsLeaderElectionEnabled, "false")
				startServerFunc = func(_ k8sutils.UtilsInterface, opts ServerOpts) (*Server, error) {
					// must defer writing to the channel so all goroutines can finish running,
					// avoiding data races triggered by resetting the default func vars in the afterEach() func.
					defer func() { runningCh <- "running" }()

					return &Server{
						Opts: opts,
					}, nil
				}
				k8sInitFunc = func(_ string, _ string, _ bool, _ time.Duration, _ *k8sutils.KubernetesClient) (*k8sutils.K8sUtils, error) {
					return &k8sutils.K8sUtils{
						KubernetesClient: k8sutils.KubernetesClient{
							Clientset: fake.NewSimpleClientset(),
						},
					}, nil
				}
			},
			want:    "running",
			wantErr: false,
		},
		{
			name: "execute main() with leader election",
			setup: func() {
				runFunc = func(_ context.Context) {
					runningCh <- "running"
				}

				t.Setenv(common.EnvIsLeaderElectionEnabled, "true")
				t.Setenv(common.EnvWatchNameSpace, common.DefaultNameSpace)

				startServerFunc = func(_ k8sutils.UtilsInterface, opts ServerOpts) (*Server, error) {
					return &Server{
						Opts: opts,
					}, nil
				}

				k8sInitFunc = func(_ string, _ string, _ bool, _ time.Duration, _ *k8sutils.KubernetesClient) (*k8sutils.K8sUtils, error) {
					return &k8sutils.K8sUtils{
						KubernetesClient: k8sutils.KubernetesClient{
							Clientset: fake.NewSimpleClientset(),
						},
					}, nil
				}
			},
			want:    "running",
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(_ *testing.T) {
			defer afterEach()
			tt.setup()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			go main()

			select {
			case running := <-runningCh:
				switch running {
				case "running":
					if tt.want != "running" {
						t.Errorf("main() = %v, want %v", running, tt.want)
					}

				case "not running":
					if tt.want != "not running" {
						t.Errorf("main() = %v, want %v", running, tt.want)
					}
				}
			case <-ctx.Done():
				t.Errorf("timed out waiting for driver to run")
			}
		})
	}
}

func TestRun(t *testing.T) {
	defaultRunFunc := runFunc
	defaultGetKubeClientSetFunc := k8sInitFunc
	defaultRunLeaderElectionFunc := runWithLeaderElectionFunc
	defaultStartServerFunc := startServerFunc

	afterEach := func() {
		runFunc = defaultRunFunc
		k8sInitFunc = defaultGetKubeClientSetFunc
		runWithLeaderElectionFunc = defaultRunLeaderElectionFunc
		startServerFunc = defaultStartServerFunc
	}

	runningCh := make(chan string)
	tests := []struct {
		name    string
		setup   func()
		want    string
		wantErr bool
		errMsg  string
	}{
		{
			name: "execute run sucess",
			setup: func() {
				t.Setenv(common.EnvIsLeaderElectionEnabled, "false")
				startServerFunc = func(_ k8sutils.UtilsInterface, opts ServerOpts) (*Server, error) {
					return &Server{
						Opts: opts,
					}, nil
				}
				k8sInitFunc = func(_ string, _ string, _ bool, _ time.Duration, _ *k8sutils.KubernetesClient) (*k8sutils.K8sUtils, error) {
					return &k8sutils.K8sUtils{
						KubernetesClient: k8sutils.KubernetesClient{
							Clientset: fake.NewSimpleClientset(),
						},
					}, nil
				}
				runFunc = func(_ context.Context) {
					runningCh <- "running"
				}
			},
			want:    "running",
			wantErr: false,
			errMsg:  "",
		},
		{
			name: "execute run start server failure",
			setup: func() {
				t.Setenv(common.EnvIsLeaderElectionEnabled, "false")
				k8sInitFunc = func(_ string, _ string, _ bool, _ time.Duration, _ *k8sutils.KubernetesClient) (*k8sutils.K8sUtils, error) {
					return &k8sutils.K8sUtils{
						KubernetesClient: k8sutils.KubernetesClient{
							Clientset: fake.NewSimpleClientset(),
						},
					}, nil
				}
				startServerFunc = func(_ k8sutils.UtilsInterface, _ ServerOpts) (*Server, error) {
					runningCh <- "should not be running"
					return nil, errors.New("error, start server failed")
				}
			},
			want:    "should not be running",
			wantErr: true,
			errMsg:  "error, start server failed",
		},
		{
			name: "execute run k8s init failure",
			setup: func() {
				t.Setenv(common.EnvIsLeaderElectionEnabled, "false")
				k8sInitFunc = func(_ string, _ string, _ bool, _ time.Duration, _ *k8sutils.KubernetesClient) (*k8sutils.K8sUtils, error) {
					return nil, errors.New("error, k8s init failed")
				}
			},
			want:    "",
			wantErr: true,
			errMsg:  "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(_ *testing.T) {
			defer afterEach()

			tt.setup()

			ctx, cancel := context.WithTimeout(context.Background(), time.Second*20)
			defer cancel()

			errCh := make(chan error)
			go func() {
				errCh <- run(ctx)
			}()

			select {
			case running := <-runningCh:
				if running != tt.want {
					t.Errorf("Run() = %v, want %v", running, tt.want)
				}
			case e := <-errCh:
				if (e != nil) != tt.wantErr {
					t.Errorf("Run() error = %v, wantErr %v", e, tt.wantErr)
				}
			case <-ctx.Done():
				t.Errorf("Run() timed out")
			}
		})
	}
}

func TestUpdateRevProxyLogParams(t *testing.T) {
	tests := []struct {
		name        string
		format      string
		logLevel    string
		expectLevel csmlog.Level
	}{
		{"Default values", "", "", csmlog.InfoLevel},
		{"Valid JSON format", "json", "info", csmlog.InfoLevel},
		{"Valid Text format", "text", "warn", csmlog.WarnLevel},
		{"Invalid format defaults to text", "xml", "error", csmlog.ErrorLevel},
		{"Invalid log level defaults to info", "json", "invalid", csmlog.InfoLevel},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(_ *testing.T) {
			updateRevProxyLogParams(tt.format, tt.logLevel)

			// Validate log level
			assert.Equal(t, tt.expectLevel, csmlog.GetLevel())
		})
	}
}

func TestK8sInitFunc(t *testing.T) {
	tests := []struct {
		name        string
		kubeClient  *k8sutils.KubernetesClient
		expectError bool
		expectNil   bool
	}{
		{
			name: "Successful Initialization",
			kubeClient: &k8sutils.KubernetesClient{
				Clientset:         fake.NewSimpleClientset(),
				RestForConfigFunc: func() (*rest.Config, error) { return &rest.Config{}, nil },
				NewForConfigFunc: func(_ *rest.Config) (kubernetes.Interface, error) {
					return fake.NewSimpleClientset(), nil
				},
				GetPathFromEnvFunc: func() string { return "./" },
			},
			expectError: false,
			expectNil:   false,
		},
		{
			name: "Failed Initialization",
			kubeClient: &k8sutils.KubernetesClient{
				Clientset:         fake.NewSimpleClientset(),
				RestForConfigFunc: func() (*rest.Config, error) { return &rest.Config{}, nil },
				NewForConfigFunc: func(_ *rest.Config) (kubernetes.Interface, error) {
					return nil, errors.New("error")
				},
				GetPathFromEnvFunc: func() string { return "./" },
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(_ *testing.T) {
			resyncPeriod := 10 * time.Second
			k8sUtils, err := k8sInitFunc("default", "/tmp/certs", true, resyncPeriod, tt.kubeClient)

			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			if tt.expectNil {
				assert.Nil(t, k8sUtils)
			} else {
				assert.NotNil(t, k8sUtils)
			}
		})
	}
}

func TestSetup(t *testing.T) {
	origUseSecret := os.Getenv(common.EnvReverseProxyUseSecret)
	origTokenFile := os.Getenv(common.EnvProxyAuthTokenFile)
	origDeployAsSidecar := os.Getenv("DeployAsSidecar")
	defer func() {
		os.Setenv(common.EnvReverseProxyUseSecret, origUseSecret)
		os.Setenv(common.EnvProxyAuthTokenFile, origTokenFile)
		os.Setenv("DeployAsSidecar", origDeployAsSidecar)
	}()

	tests := []struct {
		name        string
		setupFunc   func() func()
		expectError bool
	}{
		{
			name: "Setup with invalid config directory",
			setupFunc: func() func() {
				origUseSecret := os.Getenv(common.EnvReverseProxyUseSecret)
				origDeployAsSidecar := os.Getenv("DeployAsSidecar")
				os.Setenv(common.EnvReverseProxyUseSecret, "false")
				os.Setenv("DeployAsSidecar", "false")
				opts := ServerOpts{
					ConfigDir:      "/nonexistent-dir",
					ConfigFileName: "config.yaml",
				}
				server := &Server{Opts: opts}
				err := server.Setup(k8smock.Init())
				if err == nil {
					t.Errorf("Expected error for invalid config directory")
				}
				return func() {
					os.Setenv(common.EnvReverseProxyUseSecret, origUseSecret)
					os.Setenv("DeployAsSidecar", origDeployAsSidecar)
				}
			},
			expectError: false,
		},
		{
			name: "Setup with secret mode but invalid secret path",
			setupFunc: func() func() {
				origUseSecret := os.Getenv(common.EnvReverseProxyUseSecret)
				origSecretPath := os.Getenv(common.EnvSecretFilePath)
				origParamsPath := os.Getenv(common.EnvPowermaxConfigPath)
				origDeployAsSidecar := os.Getenv("DeployAsSidecar")
				os.Setenv(common.EnvReverseProxyUseSecret, "true")
				os.Setenv(common.EnvSecretFilePath, "/nonexistent/secret.yaml")
				os.Setenv(common.EnvPowermaxConfigPath, "/nonexistent/params.yaml")
				os.Setenv("DeployAsSidecar", "false")
				opts := ServerOpts{
					ConfigDir:      common.TempConfigDir,
					ConfigFileName: tmpSAConfigFile,
				}
				server := &Server{Opts: opts}
				err := server.Setup(k8smock.Init())
				if err == nil {
					t.Errorf("Expected error for invalid secret path")
				}
				return func() {
					os.Setenv(common.EnvReverseProxyUseSecret, origUseSecret)
					os.Setenv(common.EnvSecretFilePath, origSecretPath)
					os.Setenv(common.EnvPowermaxConfigPath, origParamsPath)
					os.Setenv("DeployAsSidecar", origDeployAsSidecar)
				}
			},
			expectError: false,
		},
		{
			name: "Setup with invalid params config path in secret mode",
			setupFunc: func() func() {
				origUseSecret := os.Getenv(common.EnvReverseProxyUseSecret)
				origParamsPath := os.Getenv(common.EnvPowermaxConfigPath)
				origDeployAsSidecar := os.Getenv("DeployAsSidecar")
				os.Setenv(common.EnvReverseProxyUseSecret, "true")
				os.Setenv(common.EnvPowermaxConfigPath, "/nonexistent/params.yaml")
				os.Setenv("DeployAsSidecar", "false")
				opts := ServerOpts{
					ConfigDir:      common.TempConfigDir,
					ConfigFileName: tmpSAConfigFile,
				}
				server := &Server{Opts: opts}
				err := server.Setup(k8smock.Init())
				// This should fail because params config path is invalid
				if err == nil {
					t.Errorf("Expected error for invalid params config path")
				}
				return func() {
					os.Setenv(common.EnvReverseProxyUseSecret, origUseSecret)
					os.Setenv(common.EnvPowermaxConfigPath, origParamsPath)
					os.Setenv("DeployAsSidecar", origDeployAsSidecar)
				}
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(_ *testing.T) {
			cleanup := tt.setupFunc()
			defer cleanup()
		})
	}
}

func TestIsSidecarMode(t *testing.T) {
	tests := []struct {
		name          string
		setupFunc     func() func()
		expectSidecar bool
	}{
		{
			name: "DeployAsSidecar explicitly set to true",
			setupFunc: func() func() {
				origDeployAsSidecar := os.Getenv("DeployAsSidecar")
				origPodName := os.Getenv("POD_NAME")
				origEndpoint := os.Getenv("X_CSI_POWERMAX_ENDPOINT")
				os.Setenv("DeployAsSidecar", "true")
				os.Unsetenv("POD_NAME")
				os.Unsetenv("X_CSI_POWERMAX_ENDPOINT")
				return func() {
					os.Setenv("DeployAsSidecar", origDeployAsSidecar)
					os.Setenv("POD_NAME", origPodName)
					os.Setenv("X_CSI_POWERMAX_ENDPOINT", origEndpoint)
				}
			},
			expectSidecar: true,
		},
		{
			name: "DeployAsSidecar explicitly set to false",
			setupFunc: func() func() {
				origDeployAsSidecar := os.Getenv("DeployAsSidecar")
				origPodName := os.Getenv("POD_NAME")
				origEndpoint := os.Getenv("X_CSI_POWERMAX_ENDPOINT")
				os.Setenv("DeployAsSidecar", "false")
				os.Unsetenv("POD_NAME")
				os.Unsetenv("X_CSI_POWERMAX_ENDPOINT")
				return func() {
					os.Setenv("DeployAsSidecar", origDeployAsSidecar)
					os.Setenv("POD_NAME", origPodName)
					os.Setenv("X_CSI_POWERMAX_ENDPOINT", origEndpoint)
				}
			},
			expectSidecar: false,
		},
		{
			name: "DeployAsSidecar set to 1",
			setupFunc: func() func() {
				origDeployAsSidecar := os.Getenv("DeployAsSidecar")
				origPodName := os.Getenv("POD_NAME")
				origEndpoint := os.Getenv("X_CSI_POWERMAX_ENDPOINT")
				os.Setenv("DeployAsSidecar", "1")
				os.Unsetenv("POD_NAME")
				os.Unsetenv("X_CSI_POWERMAX_ENDPOINT")
				return func() {
					os.Setenv("DeployAsSidecar", origDeployAsSidecar)
					os.Setenv("POD_NAME", origPodName)
					os.Setenv("X_CSI_POWERMAX_ENDPOINT", origEndpoint)
				}
			},
			expectSidecar: true,
		},
		{
			name: "DeployAsSidecar set to yes",
			setupFunc: func() func() {
				origDeployAsSidecar := os.Getenv("DeployAsSidecar")
				origPodName := os.Getenv("POD_NAME")
				origEndpoint := os.Getenv("X_CSI_POWERMAX_ENDPOINT")
				os.Setenv("DeployAsSidecar", "yes")
				os.Unsetenv("POD_NAME")
				os.Unsetenv("X_CSI_POWERMAX_ENDPOINT")
				return func() {
					os.Setenv("DeployAsSidecar", origDeployAsSidecar)
					os.Setenv("POD_NAME", origPodName)
					os.Setenv("X_CSI_POWERMAX_ENDPOINT", origEndpoint)
				}
			},
			expectSidecar: true,
		},
		{
			name: "DeployAsSidecar not set, but CSI env vars present and pod name indicates CSI driver",
			setupFunc: func() func() {
				origDeployAsSidecar := os.Getenv("DeployAsSidecar")
				origPodName := os.Getenv("POD_NAME")
				origEndpoint := os.Getenv("X_CSI_POWERMAX_ENDPOINT")
				os.Unsetenv("DeployAsSidecar")
				os.Setenv("POD_NAME", "csi-powermax-controller-abc123")
				os.Setenv("X_CSI_POWERMAX_ENDPOINT", "https://unisphere.example.com")
				return func() {
					os.Setenv("DeployAsSidecar", origDeployAsSidecar)
					os.Setenv("POD_NAME", origPodName)
					os.Setenv("X_CSI_POWERMAX_ENDPOINT", origEndpoint)
				}
			},
			expectSidecar: true,
		},
		{
			name: "DeployAsSidecar not set, CSI env vars present but pod name does not indicate CSI driver",
			setupFunc: func() func() {
				origDeployAsSidecar := os.Getenv("DeployAsSidecar")
				origPodName := os.Getenv("POD_NAME")
				origEndpoint := os.Getenv("X_CSI_POWERMAX_ENDPOINT")
				os.Unsetenv("DeployAsSidecar")
				os.Setenv("POD_NAME", "my-app-xyz")
				os.Setenv("X_CSI_POWERMAX_ENDPOINT", "https://unisphere.example.com")
				return func() {
					os.Setenv("DeployAsSidecar", origDeployAsSidecar)
					os.Setenv("POD_NAME", origPodName)
					os.Setenv("X_CSI_POWERMAX_ENDPOINT", origEndpoint)
				}
			},
			expectSidecar: false,
		},
		{
			name: "DeployAsSidecar not set, pod name indicates CSI driver but no CSI env vars",
			setupFunc: func() func() {
				origDeployAsSidecar := os.Getenv("DeployAsSidecar")
				origPodName := os.Getenv("POD_NAME")
				origEndpoint := os.Getenv("X_CSI_POWERMAX_ENDPOINT")
				os.Unsetenv("DeployAsSidecar")
				os.Setenv("POD_NAME", "csi-powermax-node-abc123")
				os.Unsetenv("X_CSI_POWERMAX_ENDPOINT")
				return func() {
					os.Setenv("DeployAsSidecar", origDeployAsSidecar)
					os.Setenv("POD_NAME", origPodName)
					os.Setenv("X_CSI_POWERMAX_ENDPOINT", origEndpoint)
				}
			},
			expectSidecar: false,
		},
		{
			name: "DeployAsSidecar not set, no CSI env vars or pod name",
			setupFunc: func() func() {
				origDeployAsSidecar := os.Getenv("DeployAsSidecar")
				origPodName := os.Getenv("POD_NAME")
				origEndpoint := os.Getenv("X_CSI_POWERMAX_ENDPOINT")
				os.Unsetenv("DeployAsSidecar")
				os.Unsetenv("POD_NAME")
				os.Unsetenv("X_CSI_POWERMAX_ENDPOINT")
				return func() {
					os.Setenv("DeployAsSidecar", origDeployAsSidecar)
					os.Setenv("POD_NAME", origPodName)
					os.Setenv("X_CSI_POWERMAX_ENDPOINT", origEndpoint)
				}
			},
			expectSidecar: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(_ *testing.T) {
			cleanup := tt.setupFunc()
			defer cleanup()
			result := isSidecarMode()
			if result != tt.expectSidecar {
				t.Errorf("isSidecarMode() = %v, want %v", result, tt.expectSidecar)
			}
		})
	}
}

func TestEventHandler(t *testing.T) {
	tests := []struct {
		name        string
		setupFunc   func() func()
		expectError bool
	}{
		{
			name: "EventHandler with mounted secret enabled",
			setupFunc: func() func() {
				origUseSecret := os.Getenv(common.EnvReverseProxyUseSecret)
				os.Setenv(common.EnvReverseProxyUseSecret, "true")
				server := &Server{}
				server.SetConfig(&config.ProxyConfig{})
				secret := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-secret",
						Namespace: common.DefaultNameSpace,
					},
				}
				server.EventHandler(k8smock.Init(), secret)
				return func() {
					os.Setenv(common.EnvReverseProxyUseSecret, origUseSecret)
				}
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(_ *testing.T) {
			cleanup := tt.setupFunc()
			defer cleanup()
		})
	}
}

func TestSignalHandler(_ *testing.T) {
	server := &Server{
		HTTPServer: &http.Server{},
		SigChan:    make(chan os.Signal, 1),
	}
	server.SignalHandler(k8smock.Init())
	// Send a signal to trigger the handler
	time.Sleep(50 * time.Millisecond)
	server.SigChan <- syscall.SIGHUP
	time.Sleep(100 * time.Millisecond)
}

func TestStart(t *testing.T) {
	proxy, err := proxy.NewProxy(config.ProxyConfig{
		Port: "8080",
	})
	if err != nil {
		t.Fatalf("Failed to create proxy: %v", err)
	}
	server := &Server{
		Port:       "8080",
		Proxy:      proxy,
		HTTPServer: &http.Server{},
	}
	// Start the server in a goroutine
	go server.Start()
	// Wait a bit for the server to start
	time.Sleep(100 * time.Millisecond)
}

func TestStartServerFuncFailure(t *testing.T) {
	stopServers()

	opts := getServerOpts()
	// Invalid config file
	opts.ConfigFileName = "invalid.yaml"
	opts.ConfigDir = "./invalid-dir"
	os.Setenv(common.EnvReverseProxyUseSecret, "false")
	_, err := startServerFunc(k8smock.Init(), opts)
	if err == nil {
		t.Errorf("expecting server to not start, but it was started")
	}
}

// TestMainLeaderElectionUsesEnvNamespace is a regression test for the defect where
// main() called k8sInitFunc with common.DefaultNameSpace / common.DefaultCertDirName
// (hardcoded) instead of the env-var-configured values.  Because k8sutils.Init retains
// the first singleton, the wrong namespace was locked in before run() could use the
// correct one, so Secrets/informers pointed at the wrong namespace.
func TestMainLeaderElectionUsesEnvNamespace(t *testing.T) {
	const customNS = "my-powermax-ns"
	const customCertDir = "my-certs"

	origK8sInit := k8sInitFunc
	origRunWithLE := runWithLeaderElectionFunc
	defer func() {
		k8sInitFunc = origK8sInit
		runWithLeaderElectionFunc = origRunWithLE
	}()

	t.Setenv(common.EnvIsLeaderElectionEnabled, "true")
	t.Setenv(common.EnvWatchNameSpace, customNS)
	t.Setenv(common.EnvCertDirName, customCertDir)
	t.Setenv(common.EnvInClusterConfig, "false")

	var gotNamespace, gotCertDir string
	k8sInitFunc = func(ns string, certDir string, _ bool, _ time.Duration, _ *k8sutils.KubernetesClient) (*k8sutils.K8sUtils, error) {
		gotNamespace = ns
		gotCertDir = certDir
		return &k8sutils.K8sUtils{
			KubernetesClient: k8sutils.KubernetesClient{
				Clientset: fake.NewSimpleClientset(),
			},
		}, nil
	}

	// Prevent actual leader election from running.
	done := make(chan struct{})
	runWithLeaderElectionFunc = func(_ *k8sutils.KubernetesClient) error {
		close(done)
		return nil
	}

	go main()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for main() to reach leader election")
	}

	assert.Equal(t, customNS, gotNamespace,
		"main() must pass the env-configured namespace to k8sInitFunc, not the hardcoded default")
	assert.Equal(t, customCertDir, gotCertDir,
		"main() must pass the env-configured certDir to k8sInitFunc, not the hardcoded default")
}
