#!/usr/bin/env python3
"""Code moved out of the app or apple/Shared into a Swift package does not flow back (#7891, #7895, #49348).

Each group of files that moves adds its names here: the file may not reappear in apple/Shared, and no Swift file
in the hosts may define the moved types again. There is no count of the folder's files or lines.

  python3 scripts/test/test_apple_shared_loose.py
"""
from pathlib import Path
import re
import sys
import unittest

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(Path(__file__).resolve().parent))
from test_apple_module_refs import blank, swift_files as production_sources  # noqa: E402

APPLE = ROOT / "apple"

# package -> (moved files, directories that left Shared, types the package now owns)
MOVED = {
    "PersonaChat": (
        ["ComposerBannerCoordinator.swift"],
        [],
        ["ComposerBannerCoordinator", "ComposerAdvisoryBanner"],
    ),
    "PersonaClientInfo": (
        ["AppVersion.swift", "RequestClientMetadata.swift"],
        [],
        ["AppVersion", "RequestClientMetadata"],
    ),
    "PersonaWire": (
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
        for package, (files, _, _) in MOVED.items():
            sources = APPLE / 'Packages' / package / 'Sources' / package
            for name in files:
                self.assertTrue((sources / name).is_file(), f"{package} is missing {name}")

    def test_chat_logic_stays_independent_of_the_host_and_ui(self):
        package = APPLE / 'Packages/PersonaChat'
        manifest = blank((package / 'Package.swift').read_text())
        self.assertNotRegex(manifest, r'\.\s*(?:package|binaryTarget|systemLibrary|plugin)\s*\(')
        self.assertNotRegex(manifest, r'\.\s*target\s*\([^)]*\bdependencies\s*:')
        for source in (package / 'Sources').rglob('*.swift'):
            code = blank(source.read_text())
            imports = set(re.findall(r'\bimport\s+`?(\w+)', code))
            self.assertFalse(imports - {'Swift', 'Foundation'}, f'{source}: unexpected imports {imports}')
            self.assertNotRegex(code, r'\b(?:SwiftUI|UIKit|AppKit|AppModel|ChatView)\b|@_exported\b', source)

    def test_chat_composer_and_its_tests_use_the_package_directly(self):
        chat = APPLE / 'Persona/Views/Chat'
        tests = 'ComposerBannerCoordinatorTests.swift'
        self.assertFalse((chat / 'ComposerBannerCoordinator.swift').exists())
        self.assertFalse((APPLE / 'PersonaTests' / tests).exists())
        suite = APPLE / 'Packages/PersonaChat/Tests/PersonaChatTests' / tests
        self.assertRegex(blank(suite.read_text()), r'(?m)^\s*(?:@testable\s+)?import\s+PersonaChat\s*$')
        host = blank((chat / 'ChatComposerHost.swift').read_text())
        self.assertRegex(host, r'(?m)^\s*import\s+PersonaChat\s*$')
        self.assertIn('ComposerBannerCoordinator.advisory', host)
        for source in production_sources():
            text = (ROOT / source).read_text()
            if 'PersonaChat' in text:
                self.assertNotRegex(blank(text), r'@_exported\s+import\s+`?PersonaChat\b', source)

    def test_files_do_not_reappear_in_shared(self):
        for package, (files, dirs, _) in MOVED.items():
            for name in files:
                self.assertFalse((APPLE / "Shared" / name).exists(), f"{name} lives in {package}")
            for name in dirs:
                self.assertFalse((APPLE / "Shared" / name).exists(), f"{name}/ lives in {package}")

    def test_types_are_not_defined_again(self):
        for package, (_, _, types) in MOVED.items():
            for f in swift_files():
                text = f.read_text(encoding="utf-8")
                for t in types:
                    found = re.search(rf"^\s*(?:\w+\s+)*(?:enum|struct|class|actor)\s+{t}\b", text, re.M)
                    self.assertIsNone(found, f"{f.relative_to(ROOT).as_posix()} defines {t}, which {package} owns")


if __name__ == "__main__":
    unittest.main()
