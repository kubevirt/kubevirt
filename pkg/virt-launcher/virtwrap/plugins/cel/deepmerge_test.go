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

    "github.com/google/cel-go/common/types"
    "github.com/google/cel-go/common/types/ref"
    . "github.com/onsi/ginkgo/v2"
    . "github.com/onsi/gomega"
)

type mergeNested struct {
    Label string
    Count int64
}

type mergeTarget struct {
    Name       string
    Enabled    bool
    Count      int64
    OptString  *string
    OptInt     *int64
    Nested     mergeNested
    OptNested  *mergeNested
    Tags       []string
    Items      []mergeNested
    PtrItems   []*mergeNested
    unexported string
}

var _ = Describe("deepMerge", func() {
    It("updates only explicitly set scalar fields and leaves others untouched", func() {
        target := mergeTarget{
            Name:    "original",
            Enabled: true,
            Count:   10,
        }
        partial := &objectVal{
            fields: map[string]ref.Val{
                "Name": types.String("updated"),
            },
        }

        err := deepMerge(reflect.ValueOf(&target), partial)
        Expect(err).NotTo(HaveOccurred())
        Expect(target.Name).To(Equal("updated"))
        Expect(target.Enabled).To(BeTrue())
        Expect(target.Count).To(Equal(int64(10)))
    })

    It("clears fields when given nil or types.NullValue", func() {
        opt := "present"
        target := mergeTarget{
            Name:      "to-clear",
            OptString: &opt,
            Tags:      []string{"a", "b"},
        }
        partial := &objectVal{
            fields: map[string]ref.Val{
                "Name":      types.NullValue,
                "OptString": nil,
                "Tags":      types.NullValue,
            },
        }

        err := deepMerge(reflect.ValueOf(&target), partial)
        Expect(err).NotTo(HaveOccurred())
        Expect(target.Name).To(BeEmpty())
        Expect(target.OptString).To(BeNil())
        Expect(target.Tags).To(BeNil())
    })

    It("sets pointer-to-scalar fields", func() {
        target := mergeTarget{}
        partial := &objectVal{
            fields: map[string]ref.Val{
                "OptString": types.String("hello"),
                "OptInt":    types.Int(42),
            },
        }

        err := deepMerge(reflect.ValueOf(&target), partial)
        Expect(err).NotTo(HaveOccurred())
        Expect(target.OptString).NotTo(BeNil())
        Expect(*target.OptString).To(Equal("hello"))
        Expect(target.OptInt).NotTo(BeNil())
        Expect(*target.OptInt).To(Equal(int64(42)))
    })

    It("recursively merges nested structs and initializes nil nested pointers", func() {
        target := mergeTarget{
            Nested: mergeNested{
                Label: "keep-me",
                Count: 5,
            },
        }
        partial := &objectVal{
            fields: map[string]ref.Val{
                "Nested": &objectVal{
                    fields: map[string]ref.Val{
                        "Count": types.Int(99),
                    },
                },
                "OptNested": &objectVal{
                    fields: map[string]ref.Val{
                        "Label": types.String("created"),
                    },
                },
            },
        }

        err := deepMerge(reflect.ValueOf(&target), partial)
        Expect(err).NotTo(HaveOccurred())
        Expect(target.Nested.Label).To(Equal("keep-me"))
        Expect(target.Nested.Count).To(Equal(int64(99)))
        Expect(target.OptNested).NotTo(BeNil())
        Expect(target.OptNested.Label).To(Equal("created"))
    })

    It("initializes a nil struct pointer passed as base", func() {
        var ptr *mergeTarget
        base := reflect.ValueOf(&ptr).Elem()
        partial := &objectVal{
            fields: map[string]ref.Val{
                "Name": types.String("from-nil"),
            },
        }

        err := deepMerge(base, partial)
        Expect(err).NotTo(HaveOccurred())
        Expect(ptr).NotTo(BeNil())
        Expect(ptr.Name).To(Equal("from-nil"))
    })

    It("replaces slices of primitives, structs, and struct pointers wholesale", func() {
        target := mergeTarget{
            Tags: []string{"old"},
        }
        partial := &objectVal{
            fields: map[string]ref.Val{
                "Tags": types.DefaultTypeAdapter.NativeToValue([]string{"new1", "new2"}),
                "Items": types.DefaultTypeAdapter.NativeToValue([]ref.Val{
                    &objectVal{fields: map[string]ref.Val{"Label": types.String("item1"), "Count": types.Int(1)}},
                }),
                "PtrItems": types.DefaultTypeAdapter.NativeToValue([]ref.Val{
                    &objectVal{fields: map[string]ref.Val{"Label": types.String("ptr1"), "Count": types.Int(2)}},
                }),
            },
        }

        err := deepMerge(reflect.ValueOf(&target), partial)
        Expect(err).NotTo(HaveOccurred())
        Expect(target.Tags).To(Equal([]string{"new1", "new2"}))
        Expect(target.Items).To(Equal([]mergeNested{{Label: "item1", Count: 1}}))
        Expect(target.PtrItems).To(HaveLen(1))
        Expect(target.PtrItems[0]).To(Equal(&mergeNested{Label: "ptr1", Count: 2}))
    })

    It("returns an error for non-existent or unexported fields", func() {
        target := mergeTarget{}

        err := deepMerge(reflect.ValueOf(&target), &objectVal{
            fields: map[string]ref.Val{"DoesNotExist": types.String("x")},
        })
        Expect(err).To(MatchError(ContainSubstring("cannot set field DoesNotExist on mergeTarget")))

        err = deepMerge(reflect.ValueOf(&target), &objectVal{
            fields: map[string]ref.Val{"unexported": types.String("x")},
        })
        Expect(err).To(MatchError(ContainSubstring("cannot set field unexported on mergeTarget")))
    })

    It("returns an error on type conversion failure", func() {
        target := mergeTarget{}
        err := deepMerge(reflect.ValueOf(&target), &objectVal{
            fields: map[string]ref.Val{"Count": types.String("not-an-int")},
        })
        Expect(err).To(MatchError(ContainSubstring("setting field Count on mergeTarget")))
    })

    It("returns an error when slice field value is not iterable", func() {
        target := mergeTarget{}
        err := deepMerge(reflect.ValueOf(&target), &objectVal{
            fields: map[string]ref.Val{"Tags": types.Int(123)},
        })
        Expect(err).To(MatchError(ContainSubstring("list value does not support iteration")))
    })

    It("returns an error when slice element conversion or merge fails", func() {
        target := mergeTarget{}

        err := deepMerge(reflect.ValueOf(&target), &objectVal{
            fields: map[string]ref.Val{
                "Tags": types.DefaultTypeAdapter.NativeToValue([]int64{1, 2}),
            },
        })
        Expect(err).To(MatchError(ContainSubstring("converting list element")))

        err = deepMerge(reflect.ValueOf(&target), &objectVal{
            fields: map[string]ref.Val{
                "Items": types.DefaultTypeAdapter.NativeToValue([]ref.Val{
                    &objectVal{fields: map[string]ref.Val{"Unknown": types.String("bad")}},
                }),
            },
        })
        Expect(err).To(MatchError(ContainSubstring("merging list element")))
    })
})