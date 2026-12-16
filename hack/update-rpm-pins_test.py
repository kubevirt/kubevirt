#
# This file is part of the KubeVirt project
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
import importlib.util
from pathlib import Path
import unittest
from unittest import mock
import sys
import tempfile

sys.dont_write_bytecode = True

spec = importlib.util.spec_from_file_location("pins", Path(__file__).with_name("update-rpm-pins.py"))
pins = importlib.util.module_from_spec(spec)
spec.loader.exec_module(pins)


class PinTests(unittest.TestCase):
    def test_rpm_ordering(self):
        for older, newer in [("0:9-1", "0:10-1"), ("0:99-1", "1:1-1"),
                             ("0:1~rc1-1", "0:1-1"), ("0:1-1", "0:1^git1-1"),
                             ("0:1-9", "0:1-10")]:
            with self.subTest(older=older, newer=newer):
                self.assertEqual(newer, pins.select_version(older, [{older, newer}]))

    def test_common_version_across_subpackages_and_architectures(self):
        self.assertEqual("0:2-1", pins.select_version("0:1-1", [
            {"0:1-1", "0:2-1", "0:3-1"}, {"0:2-1", "0:3-1"}, {"0:2-1"}]))

    def test_missing_package_or_disjoint_versions_fail(self):
        for available in [[set()], [{"0:1-1"}, {"0:2-1"}]]:
            with self.assertRaises(ValueError):
                pins.select_version("0:1-1", available)

    def test_no_downgrade(self):
        with self.assertRaisesRegex(ValueError, "downgrade"):
            pins.select_version("1:1-1", [{"0:99-1"}])

    def test_cs9_update_preserves_cs10_defaults(self):
        source = Path(__file__).with_name("rpm-deps.sh").read_text()
        available = {pair: {"99:99999999-1"}
                     for pairs in pins.requirements(source).values() for pair in pairs}
        updated, changes = pins.update(source, "9", available, {})
        self.assertEqual(10, len(changes))
        self.assertEqual(source.split("\nelse", 1)[0], updated.split("\nelse", 1)[0])

    def test_failed_selection_does_not_write_defaults(self):
        source = Path(__file__).with_name("rpm-deps.sh").read_text()
        with tempfile.TemporaryDirectory() as directory:
            script = Path(directory) / "rpm-deps.sh"
            script.write_text(source)
            with mock.patch.object(sys, "argv", ["pins", "--stream", "10", "--script", str(script)]), \
                    mock.patch.object(pins, "discover", return_value={}):
                with self.assertRaises(ValueError):
                    pins.main()
            self.assertEqual(source, script.read_text())

    def test_real_package_lists_and_stream_isolation(self):
        source = Path(__file__).with_name("rpm-deps.sh").read_text()
        needed = pins.requirements(source)
        self.assertEqual(10, len(needed))
        self.assertIn(("qemu-kvm-device-display-virtio-gpu-ccw", "s390x"), needed["QEMU_VERSION"])
        self.assertNotIn(("qemu-kvm-device-display-virtio-gpu-ccw", "x86_64"), needed["QEMU_VERSION"])
        self.assertIn(("edk2-aarch64", "aarch64"), needed["EDK2_VERSION"])
        self.assertNotIn(("edk2-aarch64", "x86_64"), needed["EDK2_VERSION"])
        available = {pair: {"99:99999999-1"} for pairs in needed.values() for pair in pairs}
        updated, changes = pins.update(source, "10", available, {"QEMU_VERSION": "18:custom-1"})
        self.assertEqual(9, len(changes))
        self.assertEqual(source.split("\nelse", 1)[1], updated.split("\nelse", 1)[1])
        qemu_default = next(line for line in source.splitlines()
                            if line.strip().startswith("QEMU_VERSION="))
        self.assertIn(qemu_default, updated)
        self.assertIn("EDK2_VERSION=${EDK2_VERSION:-99:99999999-1}", updated)
        unchanged, changes = pins.update(updated, "10", available, {"QEMU_VERSION": "18:custom-1"})
        self.assertEqual(updated, unchanged)
        self.assertEqual([], changes)


if __name__ == "__main__":
    unittest.main()
