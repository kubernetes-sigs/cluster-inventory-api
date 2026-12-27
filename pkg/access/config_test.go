/*
Copyright 2024 The Kubernetes Authors.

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

package access

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"gopkg.in/yaml.v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientauthenticationv1 "k8s.io/client-go/pkg/apis/clientauthentication/v1"
	"k8s.io/client-go/rest"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/cluster-inventory-api/apis/v1alpha2"
)

const providerLocalEnvVarDefault = "None"

func TestAccess(t *testing.T) {
	gomega.RegisterFailHandler(ginkgo.Fail)
	ginkgo.RunSpecs(t, "Access Package Suite")
}

var _ = ginkgo.Describe("Config", func() {
	var (
		tempDir       string
		testProviders []Provider
		cfg           *Config
	)

	ginkgo.BeforeEach(func() {
		var err error
		tempDir, err = os.MkdirTemp("", "access-test")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())

		testProviders = []Provider{
			{
				Name: "test-provider-1",
				ExecConfig: &clientcmdapi.ExecConfig{
					Command:    "test-command-1",
					Args:       []string{"arg1", "arg2"},
					APIVersion: "client.authentication.k8s.io/v1beta1",
				},
			},
			{
				Name: "test-provider-2",
				ExecConfig: &clientcmdapi.ExecConfig{
					Command:    "test-command-2",
					Args:       []string{"arg3"},
					APIVersion: "client.authentication.k8s.io/v1beta1",
				},
				ProfileSourcedCLIArgsPolicy: ProfileSourcedCLIArgsPolicyAppend,
				ProfileSourcedEnvVarsPolicy: ProfileSourcedEnvVarsPolicyReplace,
			},
		}
		cfg = New(testProviders)
	})

	ginkgo.AfterEach(func() {
		if tempDir != "" {
			err := os.RemoveAll(tempDir)
			gomega.Expect(err).ToNot(gomega.HaveOccurred())
		}
	})

	ginkgo.Describe("New", func() {
		ginkgo.It("should create a new Config with provided providers", func() {
			providers := []Provider{
				{Name: "provider1", ExecConfig: &clientcmdapi.ExecConfig{Command: "cmd1"}},
				{Name: "provider2", ExecConfig: &clientcmdapi.ExecConfig{Command: "cmd2"}},
			}
			cp := New(providers)
			gomega.Expect(cp).NotTo(gomega.BeNil())
			gomega.Expect(cp.Providers).To(gomega.HaveLen(2))
			gomega.Expect(cp.Providers[0].Name).To(gomega.Equal("provider1"))
			gomega.Expect(cp.Providers[1].Name).To(gomega.Equal("provider2"))
		})

		ginkgo.It("should create a Config with empty providers", func() {
			cp := New([]Provider{})
			gomega.Expect(cp).NotTo(gomega.BeNil())
			gomega.Expect(cp.Providers).To(gomega.HaveLen(0))
		})

		ginkgo.It("should create a Config with nil providers", func() {
			cp := New(nil)
			gomega.Expect(cp).NotTo(gomega.BeNil())
			gomega.Expect(cp.Providers).To(gomega.BeNil())
		})
	})

	ginkgo.Describe("SetupProviderFileFlag", func() {
		ginkgo.It("should define a command-line flag and return a pointer to the string", func() {
			// Reset flag package for clean test
			flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ExitOnError)

			filePath := SetupProviderFileFlag()
			gomega.Expect(filePath).NotTo(gomega.BeNil())
			gomega.Expect(*filePath).To(gomega.Equal("clusterprofile-provider-file.json"))

			// Verify the flag was registered
			flagSet := flag.CommandLine
			flagValue := flagSet.Lookup("clusterprofile-provider-file")
			gomega.Expect(flagValue).NotTo(gomega.BeNil())
			gomega.Expect(flagValue.DefValue).To(gomega.Equal("clusterprofile-provider-file.json"))
		})
	})

	ginkgo.Describe("NewFromFile", func() {
		ginkgo.It("should successfully read and unmarshal a valid JSON file", func() {
			// Create a test JSON file
			testData := Config{
				Providers: []Provider{
					{
						Name: "gkeFleet",
						ExecConfig: &clientcmdapi.ExecConfig{
							APIVersion:         "client.authentication.k8s.io/v1beta1",
							Command:            "gke-gcloud-auth-plugin",
							ProvideClusterInfo: true,
						},
					},
				},
			}

			jsonData, err := json.Marshal(testData)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			testFile := filepath.Join(tempDir, "test-config.json")
			err = os.WriteFile(testFile, jsonData, 0644)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			// Test reading the file
			cp, err := NewFromFile(testFile)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(cp).NotTo(gomega.BeNil())
			gomega.Expect(cp.Providers).To(gomega.HaveLen(1))
			gomega.Expect(cp.Providers[0].Name).To(gomega.Equal("gkeFleet"))
			gomega.Expect(cp.Providers[0].ExecConfig.Command).To(gomega.Equal("gke-gcloud-auth-plugin"))
			gomega.Expect(cp.Providers[0].ProfileSourcedCLIArgsPolicy).To(gomega.HaveLen(0))
			gomega.Expect(cp.Providers[0].ProfileSourcedEnvVarsPolicy).To(gomega.HaveLen(0))
		})

		ginkgo.It("should return an error when file does not exist", func() {
			nonExistentFile := filepath.Join(tempDir, "non-existent.json")
			cp, err := NewFromFile(nonExistentFile)
			gomega.Expect(err).To(gomega.HaveOccurred())
			gomega.Expect(cp).To(gomega.BeNil())
			gomega.Expect(err.Error()).To(gomega.ContainSubstring("failed to read access config file"))
		})

		ginkgo.It("should return an error when file contains invalid JSON", func() {
			invalidJSONFile := filepath.Join(tempDir, "invalid.json")
			err := os.WriteFile(invalidJSONFile, []byte("invalid json content"), 0644)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			cp, err := NewFromFile(invalidJSONFile)
			gomega.Expect(err).To(gomega.HaveOccurred())
			gomega.Expect(cp).To(gomega.BeNil())
			gomega.Expect(err.Error()).To(gomega.ContainSubstring("failed to unmarshal access providers"))
		})

		ginkgo.It("should handle empty JSON file", func() {
			emptyJSONFile := filepath.Join(tempDir, "empty.json")
			err := os.WriteFile(emptyJSONFile, []byte("{}"), 0644)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			cp, err := NewFromFile(emptyJSONFile)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(cp).NotTo(gomega.BeNil())
			gomega.Expect(cp.Providers).To(gomega.BeEmpty())
		})
	})

	ginkgo.Describe("getExecConfigFromConfig", func() {
		ginkgo.It("should return the correct ExecConfig for existing provider", func() {
			execConfig, cliArgsPolicy, envVarsPolicy :=
				cfg.getExecConfigAndFlagsFromConfig(
					"test-provider-1",
				)
			gomega.Expect(execConfig).NotTo(gomega.BeNil())
			gomega.Expect(execConfig.Command).To(
				gomega.Equal("test-command-1"),
			)
			gomega.Expect(execConfig.Args).To(
				gomega.Equal([]string{"arg1", "arg2"}),
			)
			gomega.Expect(cliArgsPolicy).To(gomega.HaveLen(0))
			gomega.Expect(envVarsPolicy).To(gomega.HaveLen(0))
		})

		ginkgo.It("should return the correct ExecConfig for another existing provider", func() {
			execConfig, cliArgsPolicy, envVarsPolicy :=
				cfg.getExecConfigAndFlagsFromConfig(
					"test-provider-2",
				)
			gomega.Expect(execConfig).NotTo(gomega.BeNil())
			gomega.Expect(execConfig.Command).To(
				gomega.Equal("test-command-2"),
			)
			gomega.Expect(execConfig.Args).To(
				gomega.Equal([]string{"arg3"}),
			)
			gomega.Expect(cliArgsPolicy).To(
				gomega.Equal(ProfileSourcedCLIArgsPolicyAppend),
			)
			gomega.Expect(envVarsPolicy).To(
				gomega.Equal(ProfileSourcedEnvVarsPolicyReplace),
			)
		})

		ginkgo.It("should return nil for non-existing provider", func() {
			execConfig, cliArgsPolicy, envVarsPolicy :=
				cfg.getExecConfigAndFlagsFromConfig(
					"non-existent-provider",
				)
			gomega.Expect(execConfig).To(gomega.BeNil())
			gomega.Expect(cliArgsPolicy).To(
				gomega.Equal(ProfileSourcedCLIArgsPolicyIgnore),
			)
			gomega.Expect(envVarsPolicy).To(
				gomega.Equal(ProfileSourcedEnvVarsPolicyIgnore),
			)
		})

		ginkgo.It("should return nil for empty provider name", func() {
			execConfig, cliArgsPolicy, envVarsPolicy :=
				cfg.getExecConfigAndFlagsFromConfig("")
			gomega.Expect(execConfig).To(gomega.BeNil())
			gomega.Expect(cliArgsPolicy).To(
				gomega.Equal(ProfileSourcedCLIArgsPolicyIgnore),
			)
			gomega.Expect(envVarsPolicy).To(
				gomega.Equal(ProfileSourcedEnvVarsPolicyIgnore),
			)
		})

		ginkgo.It("should handle Config with no providers", func() {
			emptyCP := New([]Provider{})
			execConfig, cliArgsPolicy, envVarsPolicy :=
				emptyCP.getExecConfigAndFlagsFromConfig(
					"any-provider",
				)
			gomega.Expect(execConfig).To(gomega.BeNil())
			gomega.Expect(cliArgsPolicy).To(
				gomega.Equal(ProfileSourcedCLIArgsPolicyIgnore),
			)
			gomega.Expect(envVarsPolicy).To(
				gomega.Equal(ProfileSourcedEnvVarsPolicyIgnore),
			)
		})
	})

	ginkgo.Describe("getProviderFromClusterProfile", func() {
		var clusterProfile *v1alpha2.ClusterProfile

		ginkgo.BeforeEach(func() {
			clusterProfile = &v1alpha2.ClusterProfile{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster",
				},
				Status: v1alpha2.ClusterProfileStatus{
					AccessProviders: []v1alpha2.AccessProvider{
						{
							Name: "test-provider-1",
							Cluster: v1alpha2.Cluster{
								Server:                   "https://test-server-1.com",
								CertificateAuthorityData: []byte("test-ca-data-1"),
							},
						},
						{
							Name: "test-provider-2",
							Cluster: v1alpha2.Cluster{
								Server:                   "https://test-server-2.com",
								CertificateAuthorityData: []byte("test-ca-data-2"),
							},
						},
						{
							Name: "unsupported-provider",
							Cluster: v1alpha2.Cluster{
								Server: "https://unsupported-server.com",
							},
						},
					},
				},
			}
		})

		ginkgo.It("should return the first matching provider", func() {
			provider := cfg.getClusterAccessorFromClusterProfile(clusterProfile)
			gomega.Expect(provider).NotTo(gomega.BeNil())
			gomega.Expect(provider.Name).To(gomega.Equal("test-provider-1"))
			gomega.Expect(provider.Cluster.Server).To(gomega.Equal("https://test-server-1.com"))
		})

		ginkgo.It("should return nil when no matching provider is found", func() {
			// Create a Config with providers that don't match the ClusterProfile
			mismatchedCP := New([]Provider{
				{Name: "different-provider", ExecConfig: &clientcmdapi.ExecConfig{Command: "cmd"}},
			})
			provider := mismatchedCP.getClusterAccessorFromClusterProfile(clusterProfile)
			gomega.Expect(provider).To(gomega.BeNil())
		})

		ginkgo.It("should handle ClusterProfile with no access providers", func() {
			emptyClusterProfile := &v1alpha2.ClusterProfile{
				ObjectMeta: metav1.ObjectMeta{Name: "empty-cluster"},
				Status:     v1alpha2.ClusterProfileStatus{},
			}
			provider := cfg.getClusterAccessorFromClusterProfile(emptyClusterProfile)
			gomega.Expect(provider).To(gomega.BeNil())
		})

		ginkgo.It("should return a deep copy of the provider", func() {
			provider := cfg.getClusterAccessorFromClusterProfile(clusterProfile)
			gomega.Expect(provider).NotTo(gomega.BeNil())

			// Modify the original cluster profile
			originalServer := clusterProfile.Status.AccessProviders[0].Cluster.Server
			clusterProfile.Status.AccessProviders[0].Cluster.Server = "modified-server"

			// The returned provider should not be affected
			gomega.Expect(provider.Cluster.Server).To(gomega.Equal(originalServer))
			gomega.Expect(provider.Cluster.Server).NotTo(gomega.Equal("modified-server"))
		})
	})

	ginkgo.Describe("BuildConfigFromCP", func() {
		var clusterProfile *v1alpha2.ClusterProfile

		additionalCLIArgsData, _ := yaml.Marshal([]string{"--audience", "audience"})
		additionalEnvVarName1 := "CLIENT_ID"
		additionalEnvVarVal1 := "client-id"
		additionalEnvVarName2 := "TENANT_ID"
		additionalEnvVarVal2 := "tenant-id"
		additionalEnvVarsData, _ := yaml.Marshal(map[string]string{
			additionalEnvVarName1: additionalEnvVarVal1,
			additionalEnvVarName2: additionalEnvVarVal2,
		})
		ginkgo.BeforeEach(func() {
			clusterProfile = &v1alpha2.ClusterProfile{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cluster",
				},
				Status: v1alpha2.ClusterProfileStatus{
					AccessProviders: []v1alpha2.AccessProvider{
						{
							Name: "test-provider-1",
							Cluster: v1alpha2.Cluster{
								Server:                   "https://test-server.com",
								TLSServerName:            "tls.test-server.com",
								InsecureSkipTLSVerify:    true,
								CertificateAuthorityData: []byte("test-ca-data"),
								ProxyURL:                 "http://proxy.example.com",
								DisableCompression:       true,
								Extensions: []v1alpha2.NamedExtension{
									{
										Name: clusterExecExtensionKey,
										Extension: runtime.RawExtension{
											Raw: []byte("arbitrary-data"),
										},
									},
									{
										Name: additionalCLIArgsExtensionKey,
										Extension: runtime.RawExtension{
											Raw: additionalCLIArgsData,
										},
									},
									{
										Name: additionalEnvVarsExtensionKey,
										Extension: runtime.RawExtension{
											Raw: additionalEnvVarsData,
										},
									},
								},
							},
						},
					},
				},
			}
		})

		ginkgo.It("should return an error when no matching provider is found", func() {
			// Create a Config with providers that don't match the ClusterProfile
			mismatchedCP := New([]Provider{
				{Name: "different-provider", ExecConfig: &clientcmdapi.ExecConfig{Command: "cmd"}},
			})
			config, err := mismatchedCP.BuildConfigFromCP(clusterProfile)
			gomega.Expect(err).To(gomega.HaveOccurred())
			gomega.Expect(config).To(gomega.BeNil())
			gomega.Expect(err.Error()).To(gomega.ContainSubstring("no matching cluster accessor found for cluster profile"))
		})

		ginkgo.It("should return an error when no exec config is found", func() {
			// Create a Config with matching provider name but no ExecConfig
			noExecCP := New([]Provider{
				{Name: "test-provider-1", ExecConfig: nil},
			})
			config, err := noExecCP.BuildConfigFromCP(clusterProfile)
			gomega.Expect(err).To(gomega.HaveOccurred())
			gomega.Expect(config).To(gomega.BeNil())
			gomega.Expect(err.Error()).To(gomega.ContainSubstring("no exec config found for provider"))
		})

		ginkgo.It("should return an error when cluster extension names are duplicated", func() {
			duplicateExtension := clusterProfile.Status.AccessProviders[0].Cluster.Extensions[0]
			duplicateExtension.Extension = *duplicateExtension.Extension.DeepCopy()
			clusterProfile.Status.AccessProviders[0].Cluster.Extensions = append(
				clusterProfile.Status.AccessProviders[0].Cluster.Extensions,
				duplicateExtension,
			)
			execCP := New([]Provider{
				{Name: "test-provider-1", ExecConfig: &clientcmdapi.ExecConfig{Command: "cmd"}},
			})

			config, err := execCP.BuildConfigFromCP(clusterProfile)

			gomega.Expect(err).To(gomega.HaveOccurred())
			gomega.Expect(config).To(gomega.BeNil())
			gomega.Expect(err.Error()).To(gomega.ContainSubstring("duplicate name"))
		})

		ginkgo.It("should build config successfully (no additional CLI args/env vars)", func() {
			cred := clientauthenticationv1.ExecCredential{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "client.authentication.k8s.io/v1",
					Kind:       "ExecCredential",
				},
				Status: &clientauthenticationv1.ExecCredentialStatus{
					Token: "test-token",
				},
			}
			jsonData, err := json.Marshal(cred)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			testFile := filepath.Join(tempDir, "test-config.json")
			err = os.WriteFile(testFile, jsonData, 0644)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			providerLocalEnvVarName := "foo"
			providerLocalEnvVarVal := "bar"
			execCP := New([]Provider{
				{Name: "test-provider-1", ExecConfig: &clientcmdapi.ExecConfig{
					APIVersion: "client.authentication.k8s.io/v1",
					Command:    "cat",
					Args:       []string{testFile},
					Env: []clientcmdapi.ExecEnvVar{
						{
							Name:  providerLocalEnvVarName,
							Value: providerLocalEnvVarVal,
						},
					},
				}},
			})

			config, err := execCP.BuildConfigFromCP(clusterProfile)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(config).NotTo(gomega.BeNil())
			gomega.Expect(config.Host).To(gomega.Equal("https://test-server.com"))
			gomega.Expect(config.TLSClientConfig.CAData).To(gomega.Equal([]byte("test-ca-data")))
			gomega.Expect(config.TLSClientConfig.ServerName).To(gomega.Equal("tls.test-server.com"))
			gomega.Expect(config.TLSClientConfig.Insecure).To(gomega.BeTrue())
			gomega.Expect(config.DisableCompression).To(gomega.BeTrue())
			request := httptest.NewRequest(http.MethodGet, "https://test-server.com", nil)
			proxyURL, err := config.Proxy(request)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(proxyURL).NotTo(gomega.BeNil())
			gomega.Expect(proxyURL.String()).To(gomega.Equal("http://proxy.example.com"))
			gomega.Expect(config.ExecProvider.Command).To(gomega.Equal("cat"))
			gomega.Expect(config.ExecProvider.Args).To(gomega.Equal([]string{testFile}))
			execClusterConfig, ok := config.ExecProvider.Config.(*runtime.Unknown)
			gomega.Expect(ok).To(gomega.BeTrue())
			gomega.Expect(execClusterConfig.Raw).To(gomega.Equal([]byte("arbitrary-data")))

			wantEnvVars := []clientcmdapi.ExecEnvVar{
				{
					Name:  providerLocalEnvVarName,
					Value: providerLocalEnvVarVal,
				},
			}
			gomega.Expect(config.ExecProvider.Env).To(gomega.Equal(wantEnvVars))
		})

		ginkgo.It("should preserve zero-valued cluster transport settings", func() {
			clusterProfile.Status.AccessProviders[0].Cluster.TLSServerName = ""
			clusterProfile.Status.AccessProviders[0].Cluster.InsecureSkipTLSVerify = false
			clusterProfile.Status.AccessProviders[0].Cluster.ProxyURL = ""
			clusterProfile.Status.AccessProviders[0].Cluster.DisableCompression = false
			execCP := New([]Provider{{
				Name: "test-provider-1",
				ExecConfig: &clientcmdapi.ExecConfig{
					Command: "test-command",
				},
			}})

			config, err := execCP.BuildConfigFromCP(clusterProfile)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(config.TLSClientConfig.ServerName).To(gomega.BeEmpty())
			gomega.Expect(config.TLSClientConfig.Insecure).To(gomega.BeFalse())
			gomega.Expect(config.DisableCompression).To(gomega.BeFalse())
			// A nil Proxy keeps client-go's default (http.ProxyFromEnvironment) and
			// lets it reuse cached TLS transports.
			gomega.Expect(config.Proxy).To(gomega.BeNil())
		})

		ginkgo.DescribeTable("should reject an invalid proxy URL",
			func(proxyURL string, wantErr string) {
				clusterProfile.Status.AccessProviders[0].Cluster.ProxyURL = proxyURL
				execCP := New([]Provider{{
					Name: "test-provider-1",
					ExecConfig: &clientcmdapi.ExecConfig{
						Command: "test-command",
					},
				}})

				_, err := execCP.BuildConfigFromCP(clusterProfile)
				gomega.Expect(err).To(gomega.MatchError(gomega.ContainSubstring(wantErr)))
			},
			ginkgo.Entry("unparsable port", "http://proxy.example.com:port", "failed to parse proxy URL"),
			ginkgo.Entry("unsupported scheme", "ftp://proxy.example.com", "unsupported proxy URL scheme"),
			ginkgo.Entry("bare host and port", "localhost:3128", "unsupported proxy URL scheme"),
			ginkgo.Entry("empty scheme", "//proxy.example.com:3128", "unsupported proxy URL scheme"),
		)

		ginkgo.DescribeTable("should accept a supported proxy URL scheme",
			func(proxyURL string) {
				clusterProfile.Status.AccessProviders[0].Cluster.ProxyURL = proxyURL
				execCP := New([]Provider{{
					Name: "test-provider-1",
					ExecConfig: &clientcmdapi.ExecConfig{
						Command: "test-command",
					},
				}})

				config, err := execCP.BuildConfigFromCP(clusterProfile)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gotURL, err := config.Proxy(httptest.NewRequest(http.MethodGet, "https://test-server.com", nil))
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(gotURL.String()).To(gomega.Equal(proxyURL))
			},
			ginkgo.Entry("http", "http://proxy.example.com:3128"),
			ginkgo.Entry("https", "https://proxy.example.com:3128"),
			ginkgo.Entry("socks5", "socks5://proxy.example.com:1080"),
		)

		buildConfigWithEnvVarPolicyTest := func(
			envVarsPolicy ProfileSourcedEnvVarsPolicy,
			expectedEnvVarVal1 string,
		) {
			cred := clientauthenticationv1.ExecCredential{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "client.authentication.k8s.io/v1",
					Kind:       "ExecCredential",
				},
				Status: &clientauthenticationv1.ExecCredentialStatus{
					Token: "test-token",
				},
			}
			jsonData, err := json.Marshal(cred)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			testFile := filepath.Join(tempDir, "test-config.json")
			err = os.WriteFile(testFile, jsonData, 0644)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			execCP := New([]Provider{
				{
					Name: "test-provider-1",
					ExecConfig: &clientcmdapi.ExecConfig{
						APIVersion: "client.authentication.k8s.io/v1",
						Command:    "cat",
						Args:       []string{testFile},
						Env: []clientcmdapi.ExecEnvVar{
							{
								Name:  additionalEnvVarName1,
								Value: providerLocalEnvVarDefault,
							},
						},
					},
					ProfileSourcedCLIArgsPolicy: ProfileSourcedCLIArgsPolicyAppend,
					ProfileSourcedEnvVarsPolicy: envVarsPolicy,
				},
			})

			config, err := execCP.BuildConfigFromCP(clusterProfile)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(config).NotTo(gomega.BeNil())
			gomega.Expect(config.Host).To(gomega.Equal(
				"https://test-server.com",
			))
			gomega.Expect(config.TLSClientConfig.CAData).To(
				gomega.Equal([]byte("test-ca-data")),
			)
			gomega.Expect(config.ExecProvider.Command).To(
				gomega.Equal("cat"),
			)
			gomega.Expect(config.ExecProvider.Args).To(gomega.Equal(
				[]string{testFile, "--audience", "audience"},
			))
			gomega.Expect(config.ExecProvider.Env).To(
				gomega.HaveLen(2),
			)
			gomega.Expect(config.ExecProvider.Env).To(
				gomega.ContainElements(
					clientcmdapi.ExecEnvVar{
						Name:  additionalEnvVarName1,
						Value: expectedEnvVarVal1,
					},
					clientcmdapi.ExecEnvVar{
						Name:  additionalEnvVarName2,
						Value: additionalEnvVarVal2,
					},
				))
		}

		ginkgo.It("should order profile-sourced env vars deterministically", func() {
			want := []clientcmdapi.ExecEnvVar{
				{Name: additionalEnvVarName1, Value: additionalEnvVarVal1},
				{Name: additionalEnvVarName2, Value: additionalEnvVarVal2},
				{Name: "ZZZ_PROVIDER_LOCAL", Value: providerLocalEnvVarDefault},
			}
			for range 20 {
				execCP := New([]Provider{{
					Name: "test-provider-1",
					ExecConfig: &clientcmdapi.ExecConfig{
						Command: "cmd",
						Env: []clientcmdapi.ExecEnvVar{
							{Name: "ZZZ_PROVIDER_LOCAL", Value: providerLocalEnvVarDefault},
						},
					},
					ProfileSourcedEnvVarsPolicy: ProfileSourcedEnvVarsPolicyReplace,
				}})
				config, err := execCP.BuildConfigFromCP(clusterProfile)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(config.ExecProvider.Env).To(gomega.Equal(want))
			}
		})

		ginkgo.It("should build config with additional "+
			"CLI args (append) and env vars (replace)",
			func() {
				buildConfigWithEnvVarPolicyTest(
					ProfileSourcedEnvVarsPolicyReplace,
					additionalEnvVarVal1,
				)
			})

		ginkgo.It("should build config with additional "+
			"CLI args (append) and env vars (appendIfNotExists)",
			func() {
				buildConfigWithEnvVarPolicyTest(
					ProfileSourcedEnvVarsPolicyAppendIfNotExists,
					providerLocalEnvVarDefault,
				)
			})

		for _, policy := range []ProfileSourcedEnvVarsPolicy{
			ProfileSourcedEnvVarsPolicyAppendIfNotExists,
			ProfileSourcedEnvVarsPolicyReplace,
		} {
			for name, raw := range map[string][]byte{"null": []byte("null"), "empty": nil} {
				desc := fmt.Sprintf("should keep provider env vars when the env vars extension is %s (%s)", name, policy)
				ginkgo.It(desc, func() {
					extensions := clusterProfile.Status.AccessProviders[0].Cluster.Extensions
					extensions[2].Extension = runtime.RawExtension{Raw: raw}
					execCP := New([]Provider{{
						Name: "test-provider-1",
						ExecConfig: &clientcmdapi.ExecConfig{
							Command: "cmd",
							Env: []clientcmdapi.ExecEnvVar{
								{Name: "PROVIDER_LOCAL", Value: providerLocalEnvVarDefault},
							},
						},
						ProfileSourcedEnvVarsPolicy: policy,
					}})

					var config *rest.Config
					var err error
					gomega.Expect(func() { config, err = execCP.BuildConfigFromCP(clusterProfile) }).NotTo(gomega.Panic())
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
					gomega.Expect(config.ExecProvider.Env).To(gomega.Equal([]clientcmdapi.ExecEnvVar{
						{Name: "PROVIDER_LOCAL", Value: providerLocalEnvVarDefault},
					}))
				})
			}
		}

		ginkgo.It("should not modify the provider exec config across calls", func() {
			providerExecConfig := &clientcmdapi.ExecConfig{
				Command: "test-command",
				Args:    []string{"--provider-arg"},
				Env: []clientcmdapi.ExecEnvVar{
					{Name: additionalEnvVarName1, Value: providerLocalEnvVarDefault},
				},
			}
			wantProviderExecConfig := providerExecConfig.DeepCopy()
			execCP := New([]Provider{{
				Name:                        "test-provider-1",
				ExecConfig:                  providerExecConfig,
				ProfileSourcedCLIArgsPolicy: ProfileSourcedCLIArgsPolicyAppend,
				ProfileSourcedEnvVarsPolicy: ProfileSourcedEnvVarsPolicyReplace,
			}})

			for range 2 {
				config, err := execCP.BuildConfigFromCP(clusterProfile)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(config.ExecProvider.Args).To(gomega.Equal(
					[]string{"--provider-arg", "--audience", "audience"},
				))
				gomega.Expect(config.ExecProvider.Env).To(gomega.ConsistOf(
					clientcmdapi.ExecEnvVar{Name: additionalEnvVarName1, Value: additionalEnvVarVal1},
					clientcmdapi.ExecEnvVar{Name: additionalEnvVarName2, Value: additionalEnvVarVal2},
				))
			}
			gomega.Expect(execCP.Providers[0].ExecConfig).To(gomega.Equal(wantProviderExecConfig))
		})

		ginkgo.It("should build config successfully (ignore additional CLI args and additional env vars)", func() {
			cred := clientauthenticationv1.ExecCredential{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "client.authentication.k8s.io/v1",
					Kind:       "ExecCredential",
				},
				Status: &clientauthenticationv1.ExecCredentialStatus{
					Token: "test-token",
				},
			}
			jsonData, err := json.Marshal(cred)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			testFile := filepath.Join(tempDir, "test-config.json")
			err = os.WriteFile(testFile, jsonData, 0644)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())

			providerLocalEnvVarVal := providerLocalEnvVarDefault
			execCP := New([]Provider{
				{
					Name: "test-provider-1",
					ExecConfig: &clientcmdapi.ExecConfig{
						APIVersion: "client.authentication.k8s.io/v1",
						Command:    "cat",
						Args:       []string{testFile},
						Env: []clientcmdapi.ExecEnvVar{
							{
								Name:  additionalEnvVarName1,
								Value: providerLocalEnvVarVal,
							},
						},
					},
					ProfileSourcedCLIArgsPolicy: ProfileSourcedCLIArgsPolicyIgnore,
					ProfileSourcedEnvVarsPolicy: ProfileSourcedEnvVarsPolicyIgnore,
				},
			})

			config, err := execCP.BuildConfigFromCP(clusterProfile)
			gomega.Expect(err).NotTo(gomega.HaveOccurred())
			gomega.Expect(config).NotTo(gomega.BeNil())
			gomega.Expect(config.Host).To(gomega.Equal(
				"https://test-server.com",
			))
			gomega.Expect(config.TLSClientConfig.CAData).To(
				gomega.Equal([]byte("test-ca-data")),
			)
			gomega.Expect(config.ExecProvider.Command).To(
				gomega.Equal("cat"),
			)
			gomega.Expect(config.ExecProvider.Args).To(
				gomega.Equal([]string{testFile}),
			)
			gomega.Expect(config.ExecProvider.Env).To(gomega.HaveLen(1))
			gomega.Expect(config.ExecProvider.Env).To(
				gomega.ContainElements(
					clientcmdapi.ExecEnvVar{
						Name:  additionalEnvVarName1,
						Value: providerLocalEnvVarVal,
					},
				))
		})
	})
})
