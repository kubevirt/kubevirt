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
)

type mergeTestSub struct {
	Label string
	Count uint
}

type mergeTestStruct struct {
	Name       string
	PtrScalar  *uint
	SubVal     mergeTestSub
	SubPtr     *mergeTestSub
	ValSlice   []mergeTestSub
	PtrSlice   []*mergeTestSub
	StrSlice   []string
	StrPtrList []*string
	unexported string
}

var _ = Describe("deepMerge", func() {
	Context("nil pointer initialization", func() {
		It("should allocate a nil base pointer passed directly to deepMerge", func() {
			var domain *libvirtxml.Domain
			partial := &objectVal{
				typeName: "libvirtxml.Domain",
				fields: map[string]ref.Val{
					"Title": types.String("initialized"),
				},
			}

			err := deepMerge(reflect.ValueOf(&domain).Elem(), partial)
			Expect(err).NotTo(HaveOccurred())
			Expect(domain).NotTo(BeNil())
			Expect(domain.Title).To(Equal("initialized"))
		})

		It("should allocate nil nested pointer struct fields", func() {
			domain := &libvirtxml.Domain{Name: "vm"}
			partial := &objectVal{
				typeName: "libvirtxml.Domain",
				fields: map[string]ref.Val{
					"Memory": &objectVal{
						typeName: "libvirtxml.DomainMemory",
						fields: map[string]ref.Val{
							"Value": types.Uint(4096),
							"Unit":  types.String("MiB"),
						},
					},
				},
			}

			err := deepMerge(reflect.ValueOf(domain).Elem(), partial)
			Expect(err).NotTo(HaveOccurred())
			Expect(domain.Memory).NotTo(BeNil())
			Expect(domain.Memory.Value).To(Equal(uint(4096)))
			Expect(domain.Memory.Unit).To(Equal("MiB"))
			Expect(domain.Name).To(Equal("vm"))
		})

		It("should allocate nil pointer-to-scalar fields", func() {
			target := &mergeTestStruct{}
			partial := &objectVal{
				typeName: "mergeTestStruct",
				fields: map[string]ref.Val{
					"PtrScalar": types.Uint(7),
				},
			}

			err := deepMerge(reflect.ValueOf(target).Elem(), partial)
			Expect(err).NotTo(HaveOccurred())
			Expect(target.PtrScalar).NotTo(BeNil())
			Expect(*target.PtrScalar).To(Equal(uint(7)))
		})
	})

	Context("partial field updates", func() {
		It("should leave untouched top-level and nested struct fields intact", func() {
			domain := &libvirtxml.Domain{
				Type:  "kvm",
				Name:  "existing-vm",
				Title: "old-title",
				Memory: &libvirtxml.DomainMemory{
					Value: 2048,
					Unit:  "MiB",
				},
			}
			partial := &objectVal{
				typeName: "libvirtxml.Domain",
				fields: map[string]ref.Val{
					"Title": types.String("new-title"),
					"Memory": &objectVal{
						typeName: "libvirtxml.DomainMemory",
						fields: map[string]ref.Val{
							"Unit": types.String("KiB"),
						},
					},
				},
			}

			err := deepMerge(reflect.ValueOf(domain).Elem(), partial)
			Expect(err).NotTo(HaveOccurred())
			Expect(domain.Type).To(Equal("kvm"))
			Expect(domain.Name).To(Equal("existing-vm"))
			Expect(domain.Title).To(Equal("new-title"))
			Expect(domain.Memory).NotTo(BeNil())
			Expect(domain.Memory.Value).To(Equal(uint(2048)))
			Expect(domain.Memory.Unit).To(Equal("KiB"))
		})

		It("should merge into non-pointer nested struct fields", func() {
			target := &mergeTestStruct{
				Name: "keep",
				SubVal: mergeTestSub{
					Label: "original",
					Count: 10,
				},
			}
			partial := &objectVal{
				typeName: "mergeTestStruct",
				fields: map[string]ref.Val{
					"SubVal": &objectVal{
						typeName: "mergeTestSub",
						fields: map[string]ref.Val{
							"Count": types.Uint(42),
						},
					},
				},
			}

			err := deepMerge(reflect.ValueOf(target).Elem(), partial)
			Expect(err).NotTo(HaveOccurred())
			Expect(target.Name).To(Equal("keep"))
			Expect(target.SubVal.Label).To(Equal("original"))
			Expect(target.SubVal.Count).To(Equal(uint(42)))
		})

		It("should treat an empty partial objectVal as a no-op", func() {
			domain := &libvirtxml.Domain{Type: "kvm", Name: "vm"}
			partial := &objectVal{
				typeName: "libvirtxml.Domain",
				fields:   map[string]ref.Val{},
			}

			err := deepMerge(reflect.ValueOf(domain).Elem(), partial)
			Expect(err).NotTo(HaveOccurred())
			Expect(domain.Type).To(Equal("kvm"))
			Expect(domain.Name).To(Equal("vm"))
		})
	})

	Context("NullValue zeroing", func() {
		It("should zero scalar, pointer, and slice fields when set to NullValue", func() {
			val := uint(9)
			target := &mergeTestStruct{
				Name:      "populated",
				PtrScalar: &val,
				SubPtr:    &mergeTestSub{Label: "sub", Count: 1},
				StrSlice:  []string{"a", "b"},
				SubVal:    mergeTestSub{Label: "keep-sub", Count: 5},
			}
			partial := &objectVal{
				typeName: "mergeTestStruct",
				fields: map[string]ref.Val{
					"Name":      types.NullValue,
					"PtrScalar": types.NullValue,
					"SubPtr":    types.NullValue,
					"StrSlice":  types.NullValue,
				},
			}

			err := deepMerge(reflect.ValueOf(target).Elem(), partial)
			Expect(err).NotTo(HaveOccurred())
			Expect(target.Name).To(BeEmpty())
			Expect(target.PtrScalar).To(BeNil())
			Expect(target.SubPtr).To(BeNil())
			Expect(target.StrSlice).To(BeNil())
			Expect(target.SubVal).To(Equal(mergeTestSub{Label: "keep-sub", Count: 5}))
		})

		It("should zero a field when the map entry value is nil", func() {
			target := &mergeTestStruct{Name: "populated"}
			partial := &objectVal{
				typeName: "mergeTestStruct",
				fields: map[string]ref.Val{
					"Name": nil,
				},
			}

			err := deepMerge(reflect.ValueOf(target).Elem(), partial)
			Expect(err).NotTo(HaveOccurred())
			Expect(target.Name).To(BeEmpty())
		})
	})

	Context("slice and pointer-slice replacement", func() {
		It("should replace value-struct slices wholesale", func() {
			target := &mergeTestStruct{
				ValSlice: []mergeTestSub{
					{Label: "old-1", Count: 1},
					{Label: "old-2", Count: 2},
				},
			}
			partial := &objectVal{
				typeName: "mergeTestStruct",
				fields: map[string]ref.Val{
					"ValSlice": types.NewRefValList(types.DefaultTypeAdapter, []ref.Val{
						&objectVal{
							typeName: "mergeTestSub",
							fields: map[string]ref.Val{
								"Label": types.String("new-1"),
								"Count": types.Uint(99),
							},
						},
					}),
				},
			}

			err := deepMerge(reflect.ValueOf(target).Elem(), partial)
			Expect(err).NotTo(HaveOccurred())
			Expect(target.ValSlice).To(Equal([]mergeTestSub{
				{Label: "new-1", Count: 99},
			}))
		})

		It("should replace pointer-struct slices wholesale", func() {
			target := &mergeTestStruct{
				PtrSlice: []*mergeTestSub{
					{Label: "old-ptr-1", Count: 1},
					{Label: "old-ptr-2", Count: 2},
				},
			}
			partial := &objectVal{
				typeName: "mergeTestStruct",
				fields: map[string]ref.Val{
					"PtrSlice": types.NewRefValList(types.DefaultTypeAdapter, []ref.Val{
						&objectVal{
							typeName: "mergeTestSub",
							fields: map[string]ref.Val{
								"Label": types.String("new-ptr"),
							},
						},
					}),
				},
			}

			err := deepMerge(reflect.ValueOf(target).Elem(), partial)
			Expect(err).NotTo(HaveOccurred())
			Expect(target.PtrSlice).To(HaveLen(1))
			Expect(target.PtrSlice[0]).NotTo(BeNil())
			Expect(target.PtrSlice[0].Label).To(Equal("new-ptr"))
			Expect(target.PtrSlice[0].Count).To(Equal(uint(0)))
		})

		It("should replace scalar and pointer-to-scalar slices", func() {
			oldStr := "old"
			target := &mergeTestStruct{
				StrSlice:   []string{"x", "y"},
				StrPtrList: []*string{&oldStr},
			}
			partial := &objectVal{
				typeName: "mergeTestStruct",
				fields: map[string]ref.Val{
					"StrSlice": types.NewStringList(types.DefaultTypeAdapter, []string{"only"}),
					"StrPtrList": types.NewRefValList(types.DefaultTypeAdapter, []ref.Val{
						types.String("first"),
						types.String("second"),
					}),
				},
			}

			err := deepMerge(reflect.ValueOf(target).Elem(), partial)
			Expect(err).NotTo(HaveOccurred())
			Expect(target.StrSlice).To(Equal([]string{"only"}))
			Expect(target.StrPtrList).To(HaveLen(2))
			Expect(*target.StrPtrList[0]).To(Equal("first"))
			Expect(*target.StrPtrList[1]).To(Equal("second"))
		})

		It("should replace an existing slice with an empty slice", func() {
			target := &mergeTestStruct{
				StrSlice: []string{"a", "b"},
			}
			partial := &objectVal{
				typeName: "mergeTestStruct",
				fields: map[string]ref.Val{
					"StrSlice": types.NewRefValList(types.DefaultTypeAdapter, []ref.Val{}),
				},
			}

			err := deepMerge(reflect.ValueOf(target).Elem(), partial)
			Expect(err).NotTo(HaveOccurred())
			Expect(target.StrSlice).NotTo(BeNil())
			Expect(target.StrSlice).To(BeEmpty())
		})
	})

	Context("error handling", func() {
		It("should return an error for a non-existent field name", func() {
			domain := &libvirtxml.Domain{}
			partial := &objectVal{
				typeName: "libvirtxml.Domain",
				fields: map[string]ref.Val{
					"NoSuchField": types.String("value"),
				},
			}

			err := deepMerge(reflect.ValueOf(domain).Elem(), partial)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("cannot set field NoSuchField on Domain"))
		})

		It("should return an error for an unexported unsettable field name", func() {
			target := &mergeTestStruct{}
			partial := &objectVal{
				typeName: "mergeTestStruct",
				fields: map[string]ref.Val{
					"unexported": types.String("secret"),
				},
			}

			err := deepMerge(reflect.ValueOf(target).Elem(), partial)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("cannot set field unexported on mergeTestStruct"))
		})

		It("should return an error when setting a slice field with a non-iterable value", func() {
			target := &mergeTestStruct{}
			partial := &objectVal{
				typeName: "mergeTestStruct",
				fields: map[string]ref.Val{
					"StrSlice": types.String("not-a-list"),
				},
			}

			err := deepMerge(reflect.ValueOf(target).Elem(), partial)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("list value does not support iteration"))
		})

		It("should return an error when scalar conversion fails", func() {
			target := &mergeTestStruct{}
			partial := &objectVal{
				typeName: "mergeTestStruct",
				fields: map[string]ref.Val{
					"Name": types.Int(123),
				},
			}

			err := deepMerge(reflect.ValueOf(target).Elem(), partial)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("setting field Name on mergeTestStruct"))
		})

		It("should return an error when a primitive slice element conversion fails", func() {
			target := &mergeTestStruct{}
			partial := &objectVal{
				typeName: "mergeTestStruct",
				fields: map[string]ref.Val{
					"StrSlice": types.NewRefValList(types.DefaultTypeAdapter, []ref.Val{
						types.Int(42),
					}),
				},
			}

			err := deepMerge(reflect.ValueOf(target).Elem(), partial)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("converting list element"))
		})

		It("should return an error when an objectVal slice element merge fails", func() {
			target := &mergeTestStruct{}
			partial := &objectVal{
				typeName: "mergeTestStruct",
				fields: map[string]ref.Val{
					"ValSlice": types.NewRefValList(types.DefaultTypeAdapter, []ref.Val{
						&objectVal{
							typeName: "mergeTestSub",
							fields: map[string]ref.Val{
								"Missing": types.String("x"),
							},
						},
					}),
				},
			}

			err := deepMerge(reflect.ValueOf(target).Elem(), partial)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("merging list element"))
		})

	})
})
