/*
Copyright 2023 SUSE.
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

package rke2

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/log"

	bootstrapv1 "github.com/rancher/cluster-api-provider-rke2/bootstrap/api/v1beta2"
)

var _ = Describe("RKE2RegistryConfig", func() {
	var rke2ConfigReg RegistryScope
	BeforeEach(func() {
		rke2RegistryConfig := bootstrapv1.Registry{
			Mirrors: map[string]bootstrapv1.Mirror{
				"docker.io": {
					Endpoint: []string{
						"https://test-registry",
					},
					Rewrite: map[string]string{
						"/path-test": "/new-path-test",
					},
				},
			},
			Configs: map[string]bootstrapv1.RegistryConfig{
				"https://test-registry": {
					AuthSecret: corev1.ObjectReference{
						APIVersion: "v1",
						Kind:       "Secret",
						Namespace:  "test-ns",
						Name:       "test-auth-secret",
					},
					TLS: bootstrapv1.TLSConfig{
						TLSConfigSecret: corev1.ObjectReference{
							APIVersion: "v1",
							Kind:       "Secret",
							Namespace:  "test-ns",
							Name:       "test-tls-secret",
						},
						InsecureSkipVerify: true,
					},
				},
			},
		}

		rke2ConfigReg = RegistryScope{
			Registry: rke2RegistryConfig,
			Client: fake.NewClientBuilder().WithObjects(
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-auth-secret",
						Namespace: "test-ns",
					},
					Data: map[string][]byte{
						"username": []byte("test-username"),
						"password": []byte("test-password"),
					},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-tls-secret",
						Namespace: "test-ns",
					},
					Data: map[string][]byte{
						"tls.crt": []byte("certificate-test"),
						"tls.key": []byte("cert-key-test"),
						"ca.crt":  []byte("ca-cert-test"),
					},
				},
			).Build(),
			Ctx:    context.Background(),
			Logger: log.FromContext(context.Background()),
		}
		// secret := corev1.Secret{}
		// rke2ConfigReg.Client.Get(rke2ConfigReg.Ctx, types.NamespacedName{
		// 	Namespace: "test-ns",
		// 	Name:      "test-tls-secret",
		// }, &secret)
		// GinkgoWriter.Write(secret.Data["tls.crt"])
	},
	)

	It("should generate a valid registries.yaml file", func() {
		registryResult, files, err := GenerateRegistries(rke2ConfigReg)
		Expect(err).To(Not(HaveOccurred()))
		Expect(len(files)).To(Equal(3))

		sum := sha256.Sum256([]byte("https://test-registry"))
		expectedDir := path.Join(registryCertsPath, "https___test-registry-"+hex.EncodeToString(sum[:])[:registryDirHashLen])

		tlsMap := map[string]string{
			"tls.crt": "certificate-test",
			"tls.key": "cert-key-test",
			"ca.crt":  "ca-cert-test",
		}
		fileNameArray := []string{"tls.crt", "tls.key", "ca.crt"}
		for _, file := range files {

			found := false
			var position int
			for i, filename := range fileNameArray {
				pathSlice := strings.Split(file.Path, "/")
				origFilename := pathSlice[len(pathSlice)-1]
				if origFilename == filename {
					found = true
					position = i

					break
				}
			}
			Expect(found).To(BeTrue())
			Expect(file.Content).To(Equal(tlsMap[fileNameArray[position]]))
			Expect(file.Path).To(Equal(path.Join(expectedDir, fileNameArray[position])))
		}
		Expect(len(registryResult.Mirrors["docker.io"].Endpoint)).To(Equal(1))
		Expect(registryResult.Mirrors["docker.io"].Endpoint[0]).To(Equal("https://test-registry"))
		Expect(registryResult.Mirrors["docker.io"].Rewrite["/path-test"]).To(Equal("/new-path-test"))
		Expect(registryResult.Configs["https://test-registry"].Auth.Username).To(Equal("test-username"))
		Expect(registryResult.Configs["https://test-registry"].Auth.Password).To(Equal("test-password"))
		Expect(registryResult.Configs["https://test-registry"].TLS.CAFile).To(Equal(path.Join(expectedDir, "ca.crt")))
		Expect(registryResult.Configs["https://test-registry"].TLS.CertFile).To(Equal(path.Join(expectedDir, "tls.crt")))
		Expect(registryResult.Configs["https://test-registry"].TLS.KeyFile).To(Equal(path.Join(expectedDir, "tls.key")))
		Expect(registryResult.Configs["https://test-registry"].TLS.InsecureSkipVerify).To(BeTrue())
	})
},
)

var _ = Describe("RKE2RegistryConfig is empty", func() {
	var rke2ConfigReg RegistryScope
	BeforeEach(func() {
		rke2RegistryConfig := bootstrapv1.Registry{}
		rke2ConfigReg = RegistryScope{
			Registry: rke2RegistryConfig,
			Client:   fake.NewClientBuilder().Build(),
			Ctx:      context.Background(),
			Logger:   log.FromContext(context.Background()),
		}
	},
	)

	It("should generate a valid registries.yaml file", func() {
		registryResult, files, err := GenerateRegistries(rke2ConfigReg)
		Expect(err).To(Not(HaveOccurred()))
		Expect(len(files)).To(Equal(0))
		Expect(len(registryResult.Mirrors)).To(Equal(0))
		Expect(len(registryResult.Configs)).To(Equal(0))
	})
})

var _ = Describe("RKE2RegistryConfig is nil", func() {
	var rke2ConfigReg RegistryScope
	BeforeEach(func() {
		rke2ConfigReg = RegistryScope{
			Client: fake.NewClientBuilder().Build(),
			Ctx:    context.Background(),
			Logger: log.FromContext(context.Background()),
		}
	},
	)

	It("should generate a valid registries.yaml file", func() {
		registryResult, files, err := GenerateRegistries(rke2ConfigReg)
		Expect(err).To(Not(HaveOccurred()))
		Expect(len(files)).To(Equal(0))
		Expect(len(registryResult.Mirrors)).To(Equal(0))
		Expect(len(registryResult.Configs)).To(Equal(0))
	})
})

var _ = Describe("Multiple RKE2RegistryConfig entries", func() {
	It("should preserve credentials and isolate TLS files for each registry in deterministic order", func() {
		regA := "reg-a.example:443"
		regB := "reg-b.example:443"

		scope := RegistryScope{
			Registry: bootstrapv1.Registry{
				Mirrors: map[string]bootstrapv1.Mirror{
					"docker.io": {
						Endpoint: []string{"https://" + regA, "https://" + regB},
					},
				},
				Configs: map[string]bootstrapv1.RegistryConfig{
					regA: {
						AuthSecret: corev1.ObjectReference{Namespace: "test-ns", Name: "reg-a-auth"},
						TLS: bootstrapv1.TLSConfig{
							TLSConfigSecret: corev1.ObjectReference{Namespace: "test-ns", Name: "reg-a-tls"},
						},
					},
					regB: {
						AuthSecret: corev1.ObjectReference{Namespace: "test-ns", Name: "reg-b-auth"},
						TLS: bootstrapv1.TLSConfig{
							TLSConfigSecret: corev1.ObjectReference{Namespace: "test-ns", Name: "reg-b-tls"},
						},
					},
				},
			},
			Client: fake.NewClientBuilder().WithObjects(
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "reg-a-auth", Namespace: "test-ns"},
					Data:       map[string][]byte{"username": []byte("user-a"), "password": []byte("pass-a")},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "reg-a-tls", Namespace: "test-ns"},
					Data: map[string][]byte{
						"tls.crt": []byte("cert-a"),
						"tls.key": []byte("key-a"),
						"ca.crt":  []byte("ca-a"),
					},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "reg-b-auth", Namespace: "test-ns"},
					Data:       map[string][]byte{"username": []byte("user-b"), "password": []byte("pass-b")},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "reg-b-tls", Namespace: "test-ns"},
					Data: map[string][]byte{
						"tls.crt": []byte("cert-b"),
						"tls.key": []byte("key-b"),
						"ca.crt":  []byte("ca-b"),
					},
				},
			).Build(),
			Ctx:    context.Background(),
			Logger: log.FromContext(context.Background()),
		}

		registryResult, files, err := GenerateRegistries(scope)
		Expect(err).To(Not(HaveOccurred()))
		Expect(registryResult.Configs).To(HaveLen(2))

		const expectedTotalFiles = 6
		Expect(files).To(HaveLen(expectedTotalFiles))

		Expect(registryResult.Configs[regA].Auth.Username).To(Equal("user-a"))
		Expect(registryResult.Configs[regA].Auth.Password).To(Equal("pass-a"))
		Expect(registryResult.Configs[regB].Auth.Username).To(Equal("user-b"))
		Expect(registryResult.Configs[regB].Auth.Password).To(Equal("pass-b"))

		Expect(registryResult.Configs[regA].TLS.CAFile).ToNot(Equal(registryResult.Configs[regB].TLS.CAFile))
		Expect(registryResult.Configs[regA].TLS.CertFile).ToNot(Equal(registryResult.Configs[regB].TLS.CertFile))
		Expect(registryResult.Configs[regA].TLS.KeyFile).ToNot(Equal(registryResult.Configs[regB].TLS.KeyFile))

		expectedFiles := []bootstrapv1.File{
			{Path: registryResult.Configs[regA].TLS.CertFile, Content: "cert-a"},
			{Path: registryResult.Configs[regA].TLS.KeyFile, Content: "key-a"},
			{Path: registryResult.Configs[regA].TLS.CAFile, Content: "ca-a"},
			{Path: registryResult.Configs[regB].TLS.CertFile, Content: "cert-b"},
			{Path: registryResult.Configs[regB].TLS.KeyFile, Content: "key-b"},
			{Path: registryResult.Configs[regB].TLS.CAFile, Content: "ca-b"},
		}
		Expect(files).To(Equal(expectedFiles))

		_, secondFiles, err := GenerateRegistries(scope)
		Expect(err).To(Not(HaveOccurred()))
		Expect(secondFiles).To(Equal(files))
	})

	It("should avoid TLS file path collisions for registry keys that sanitize to the same prefix", func() {
		colonKey := "reg.example:443"
		underscoreKey := "reg.example_443"

		scope := RegistryScope{
			Registry: bootstrapv1.Registry{
				Configs: map[string]bootstrapv1.RegistryConfig{
					colonKey: {
						TLS: bootstrapv1.TLSConfig{
							TLSConfigSecret: corev1.ObjectReference{Namespace: "test-ns", Name: "ca-colon"},
						},
					},
					underscoreKey: {
						TLS: bootstrapv1.TLSConfig{
							TLSConfigSecret: corev1.ObjectReference{Namespace: "test-ns", Name: "ca-underscore"},
						},
					},
				},
			},
			Client: fake.NewClientBuilder().WithObjects(
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "ca-colon", Namespace: "test-ns"},
					Data:       map[string][]byte{"ca.crt": []byte("colon-ca")},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "ca-underscore", Namespace: "test-ns"},
					Data:       map[string][]byte{"ca.crt": []byte("underscore-ca")},
				},
			).Build(),
			Ctx:    context.Background(),
			Logger: log.FromContext(context.Background()),
		}

		registryResult, files, err := GenerateRegistries(scope)
		Expect(err).To(Not(HaveOccurred()))
		Expect(registryResult.Configs).To(HaveLen(2))
		Expect(files).To(HaveLen(2))
		Expect(registryResult.Configs[colonKey].TLS.CAFile).ToNot(Equal(registryResult.Configs[underscoreKey].TLS.CAFile))
		Expect(files).To(ConsistOf(
			bootstrapv1.File{Path: registryResult.Configs[colonKey].TLS.CAFile, Content: "colon-ca"},
			bootstrapv1.File{Path: registryResult.Configs[underscoreKey].TLS.CAFile, Content: "underscore-ca"},
		))
	})
})

var _ = Describe("sanitizeRegistryDir", func() {
	It("should keep safe hostnames unchanged", func() {
		Expect(sanitizeRegistryDir("docker.io")).To(Equal("docker.io"))
		Expect(sanitizeRegistryDir("registry-1.example.com")).To(Equal("registry-1.example.com"))
	})

	It("should distinguish keys that share a sanitized prefix and strip path separators", func() {
		colonDir := sanitizeRegistryDir("reg.example:443")
		underscoreDir := sanitizeRegistryDir("reg.example_443")
		slashDir := sanitizeRegistryDir("reg.example/443")

		Expect(colonDir).To(HavePrefix("reg.example_443-"))
		Expect(underscoreDir).To(HavePrefix("reg.example_443-"))
		Expect(slashDir).To(HavePrefix("reg.example_443-"))
		Expect(colonDir).ToNot(Equal(underscoreDir))
		Expect(colonDir).ToNot(Equal(slashDir))
		Expect(underscoreDir).ToNot(Equal(slashDir))
		Expect(slashDir).ToNot(ContainSubstring("/"))
	})

	It("should handle empty, dot, and wildcard registry keys safely", func() {
		seen := map[string]struct{}{}

		for _, key := range []string{"", ".", "..", "*"} {
			dir := sanitizeRegistryDir(key)
			Expect(dir).ToNot(BeEmpty())
			Expect(dir).ToNot(Equal("."))
			Expect(dir).ToNot(Equal(".."))
			Expect(dir).ToNot(ContainSubstring("/"))
			Expect(seen).ToNot(HaveKey(dir))

			seen[dir] = struct{}{}
		}
	})

	It("should truncate long keys while keeping distinct prefixes collision-free", func() {
		prefix := strings.Repeat("a", maxRegistryDirLen+10)
		dirA := sanitizeRegistryDir(prefix + "1")
		dirB := sanitizeRegistryDir(prefix + "2")

		Expect(dirA).To(HaveLen(maxRegistryDirLen + 1 + registryDirHashLen))
		Expect(dirB).To(HaveLen(maxRegistryDirLen + 1 + registryDirHashLen))
		Expect(dirA).ToNot(Equal(dirB))
	})
})
