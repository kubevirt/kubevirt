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

package cel

import (
	"reflect"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/google/cel-go/common/types"
	"github.com/google/cel-go/common/types/ref"

	"libvirt.org/go/libvirtxml"

	celutil "kubevirt.io/kubevirt/pkg/plugins/cel"
)

var _ = Describe("sparseProvider", func() {
	var provider *sparseProvider

	BeforeEach(func() {
		env, err := celutil.NewBaseEnv(
			celutil.WithNativeTypes(reflect.TypeOf(&libvirtxml.Domain{})),
			celutil.WithContainer("libvirtxml"),
		)
		Expect(err).NotTo(HaveOccurred())

		provider = &sparseProvider{delegate: env.CELTypeProvider()}
	})

	Context("NewValue", func() {
		It("should return a sparse objectVal containing only explicitly provided fields", func() {
			fields := map[string]ref.Val{
				"Title": types.String("custom-title"),
			}

			val := provider.NewValue("libvirtxml.Domain", fields)
			ov, ok := val.(*objectVal)
			Expect(ok).To(BeTrue())
			Expect(ov.typeName).To(Equal("libvirtxml.Domain"))
			Expect(ov.fields).To(HaveLen(1))
			Expect(ov.fields).To(HaveKeyWithValue("Title", types.String("custom-title")))
		})

		It("should preserve empty field maps for empty struct construction", func() {
			val := provider.NewValue("libvirtxml.Domain", map[string]ref.Val{})
			ov, ok := val.(*objectVal)
			Expect(ok).To(BeTrue())
			Expect(ov.typeName).To(Equal("libvirtxml.Domain"))
			Expect(ov.fields).To(BeEmpty())
		})
	})

	Context("FindStructFieldType", func() {
		It("should return false for an unknown struct type", func() {
			ft, found := provider.FindStructFieldType("libvirtxml.NonExistent", "Title")
			Expect(found).To(BeFalse())
			Expect(ft).To(BeNil())
		})

		It("should return false for an unknown field on a known struct type", func() {
			ft, found := provider.FindStructFieldType("libvirtxml.Domain", "NonExistent")
			Expect(found).To(BeFalse())
			Expect(ft).To(BeNil())
		})

		It("should handle IsSet and GetFrom for sparse *objectVal targets", func() {
			titleFT, found := provider.FindStructFieldType("libvirtxml.Domain", "Title")
			Expect(found).To(BeTrue())
			Expect(titleFT).NotTo(BeNil())
			Expect(titleFT.Type).To(Equal(types.StringType))

			descFT, found := provider.FindStructFieldType("libvirtxml.Domain", "Description")
			Expect(found).To(BeTrue())
			Expect(descFT).NotTo(BeNil())

			nameFT, found := provider.FindStructFieldType("libvirtxml.Domain", "Name")
			Expect(found).To(BeTrue())
			Expect(nameFT).NotTo(BeNil())

			ov := provider.NewValue("libvirtxml.Domain", map[string]ref.Val{
				"Title":       types.String("custom"),
				"Description": types.String(""),
			})

			Expect(titleFT.IsSet(ov)).To(BeTrue())
			Expect(descFT.IsSet(ov)).To(BeTrue())
			Expect(nameFT.IsSet(ov)).To(BeFalse())

			val, err := titleFT.GetFrom(ov)
			Expect(err).NotTo(HaveOccurred())
			Expect(val).To(Equal(types.String("custom")))

			val, err = descFT.GetFrom(ov)
			Expect(err).NotTo(HaveOccurred())
			Expect(val).To(Equal(types.String("")))

			_, err = nameFT.GetFrom(ov)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("field 'Name' not set"))
		})

		It("should delegate IsSet and GetFrom to native struct accessors", func() {
			titleFT, found := provider.FindStructFieldType("libvirtxml.Domain", "Title")
			Expect(found).To(BeTrue())

			nameFT, found := provider.FindStructFieldType("libvirtxml.Domain", "Name")
			Expect(found).To(BeTrue())

			memFT, found := provider.FindStructFieldType("libvirtxml.Domain", "Memory")
			Expect(found).To(BeTrue())

			domain := &libvirtxml.Domain{
				Title: "native-title",
			}

			Expect(titleFT.IsSet(domain)).To(BeTrue())
			Expect(nameFT.IsSet(domain)).To(BeFalse())
			Expect(memFT.IsSet(domain)).To(BeFalse())

			val, err := titleFT.GetFrom(domain)
			Expect(err).NotTo(HaveOccurred())
			Expect(val).To(Equal("native-title"))

			val, err = nameFT.GetFrom(domain)
			Expect(err).NotTo(HaveOccurred())
			Expect(val).To(Equal(""))
		})
	})

	Context("delegated type discovery", func() {
		It("should delegate FindStructType and FindStructFieldNames", func() {
			typ, found := provider.FindStructType("libvirtxml.Domain")
			Expect(found).To(BeTrue())
			Expect(typ).NotTo(BeNil())

			_, found = provider.FindStructType("libvirtxml.DoesNotExist")
			Expect(found).To(BeFalse())

			fields, found := provider.FindStructFieldNames("libvirtxml.Domain")
			Expect(found).To(BeTrue())
			Expect(fields).To(ContainElements("Title", "Name", "Memory"))

			_, found = provider.FindStructFieldNames("libvirtxml.DoesNotExist")
			Expect(found).To(BeFalse())
		})

		It("should delegate FindIdent and EnumValue", func() {
			_, found := provider.FindIdent("nonexistentIdent")
			Expect(found).To(BeFalse())

			enumVal := provider.EnumValue("nonexistentEnum")
			Expect(types.IsError(enumVal)).To(BeTrue())
		})
	})
})
