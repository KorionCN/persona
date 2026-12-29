#!/usr/bin/env python3
"""Code that moved out of the Apple app or Shared into a Swift package does not flow back (#7891, #7895, #49349).

Each group of files that moves adds its names here: the file may not reappear in its original directory, and no Swift file
in the host targets may define the moved types again. There is no count of the folder's files or lines.

  python3 scripts/test/test_apple_shared_loose.py
"""
from pathlib import Path
import re
import sys
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
from test_apple_module_refs import blank  # noqa: E402

ROOT = Path(__file__).resolve().parents[2]
APPLE = ROOT / "apple"

# package -> (original directory, files, directories, types the package now owns)
MOVED = {
    "PersonaAssistant": (
        "Persona/Views/Assistant",
        ["AssistantStartDecision.swift"],
        [],
        ["AssistantStartDecision"],
    ),
    "PersonaClientInfo": (
        "Shared",
        ["AppVersion.swift", "RequestClientMetadata.swift"],
        [],
        ["AppVersion", "RequestClientMetadata"],
    ),
    "PersonaWire": (
        "Shared",
        ["JSONValue.swift", "AppClock.swift", "AssistantCardText.swift", "AssistantViewBlocks.swift", "BrowserCookies.swift", "ChatUserInputIndex.swift", "CloudflareAccess.swift", "ExtensionActionValues.swift", "ExtensionOperation.swift", "RetryIDs.swift", "SecretReference.swift", "TaskBrief.swift", "TextMemo.swift", "UsageWindows.swift", "TokenUsage.swift", "ModelID.swift", "Closeout.swift", "ExtensionAuthState.swift", "ExtensionStreamJSON.swift", "HubTransport.swift", "Keychain.swift", "MachineMetrics.swift", "StateCache.swift", "HubFanOut.swift"],
        ["Generated"],
        ["JSONValue", "JSON", "AppClock", "AssistantCardText", "AssistantViewBlocks", "BrowserCookie", "BrowserCookies", "BrowserCookieSite", "BrowserSiteList", "ChatUserInputIndex", "CloudflareAccess", "CloudflareAccessError", "CookieFile", "CookieFileSite", "ExtensionActionInputError", "ExtensionActionValues", "ExtensionOperation", "ExtensionOperationStep", "HubAccess", "HubRedirects", "MachineUsageSeries", "MemoScope", "ModelID", "RetryIDs", "SecretReference", "TaskBrief", "TextMemo", "TokenFormat", "UsageAccount", "UsageCard", "UsageKind", "UsagePoint", "UsageRange", "UsageShare", "UsageTokens", "UsageWindow", "UsageWindows", "ClaimState", "Closeout", "Debouncer", "ExtensionAuth", "ExtensionStreamSchema", "HubFanOut", "HubTransport", "InAppTunnelRoute", "Keychain", "KeychainAccess", "LocalProxyRoute", "MachineMetrics", "MachineSystem", "MetricAlert", "MetricFormat", "MetricLevel", "MetricPoint", "MetricRange", "MetricSample", "OSFamily", "SSHRoute", "StateCache", "Throttle", "WorkArtifact"],
    ),
}


def swift_files():
    for f in APPLE.rglob("*.swift"):
        parts = f.relative_to(APPLE).parts
        if parts[0] != "Packages" and "build" not in parts:  # other packages are separate modules
            yield f


class MovedCodeStaysMoved(unittest.TestCase):
    def test_packages_own_the_moved_files(self):
        for package, (_, files, _, _) in MOVED.items():
            sources = APPLE / 'Packages' / package / 'Sources' / package
            for name in files:
                self.assertTrue((sources / name).is_file(), f"{package} is missing {name}")

    def test_files_do_not_reappear_in_the_host(self):
        for package, (origin, files, dirs, _) in MOVED.items():
            for name in files + dirs:
                self.assertFalse((APPLE / origin / name).exists(), f"{name} lives in {package}")

    def test_assistant_decisions_need_only_foundation(self):
        package = APPLE / 'Packages/PersonaAssistant'
        self.assertNotRegex(blank((package / 'Package.swift').read_text()), r'\.package\s*\(')
        for source in (package / 'Sources').rglob('*.swift'):
            code = blank(source.read_text())
            imports = set(re.findall(r'\bimport\s+(\w+)', code))
            self.assertFalse(imports - {'Foundation', 'Swift'}, f'{source.name} imports {imports}')
            self.assertNotRegex(code, r'\b(?:AppModel|PendingStart|Haptics)\b')

    def test_assistant_callers_import_the_owner_directly(self):
        for f in swift_files():
            text = f.read_text(encoding='utf-8')
            if 'PersonaAssistant' not in text and 'AssistantStartDecision' not in text:
                continue
            code = blank(text)
            self.assertNotRegex(code, r'@_exported\s+import\s+PersonaAssistant\b', str(f))
            if re.search(r'\bAssistantStartDecision\b', code):
                self.assertRegex(code, r'(?m)^import PersonaAssistant$', str(f))

    def test_types_are_not_defined_again(self):
        for f in swift_files():
            text = f.read_text(encoding="utf-8")
            for package, (_, _, _, types) in MOVED.items():
                for t in types:
                    found = re.search(rf"^\s*(?:\w+\s+)*(?:enum|struct|class|actor)\s+{t}\b", text, re.M)
                    self.assertIsNone(found, f"{f.relative_to(ROOT).as_posix()} defines {t}, which {package} owns")


if __name__ == "__main__":
    unittest.main()
