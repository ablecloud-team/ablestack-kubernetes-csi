# SPDX-License-Identifier: Apache-2.0
# Licensed under the Apache License, Version 2.0.
"""Check the 1.38 extension without network access or rewriting v1.0."""
import hashlib
import json
from pathlib import Path
import unittest

PROFILES = Path(__file__).resolve().parents[1] / 'deploy/profiles'


class IsoProfile(unittest.TestCase):
    def test_only_scope_and_qualification_change(self):
        profile = json.loads((PROFILES / 'v1.0-k8s138-amd64/profile.json').read_text())
        self.assertEqual(profile['kubernetesMinors'], ['1.38'])
        self.assertEqual(profile['qualification'], 'iso-runtime-candidate')
        profile.update(kubernetesMinors=['1.34', '1.35', '1.36', '1.37'],
                       qualification='official-sdk-build')
        original = (json.dumps(profile, indent=2) + '\n').encode()
        self.assertEqual(hashlib.sha256(original).hexdigest(),
                         '3a7d08745bbdd14030c8b1c038ffdc1c9ad6d4465d11c393a739005905689f29')

    def test_next_build_includes_previous_minors(self):
        profile = json.loads((PROFILES / 'mold-gfs2-amd64/profile.json').read_text())
        self.assertEqual(profile['kubernetesMinors'], ['1.34', '1.35', '1.36', '1.37', '1.38'])
