# Maskey's Keychain helper. The Go program runs it as
# `/usr/bin/python3 -I -S -c <this source>`: Apple's interpreter carries the
# com.apple.python3 application identifier, which gives it a data protection
# Keychain access group without a signing identity of Maskey's own, and -I -S
# keep the working directory, PYTHON* variables and site packages from
# replacing the modules imported here.
#
# Protocol: one JSON request on stdin. stdout carries a ready line once the
# host check passes, before any Keychain call, then one JSON result line.
# Nothing else is printed, and no error includes request data or a value.

import base64
import ctypes
import fcntl
import json
import os
import sys

SECURITY = "/System/Library/Frameworks/Security.framework/Security"
CORE_FOUNDATION = "/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation"
UTF8 = 0x08000100
APPLE_PYTHON = "com.apple.python3"

ERR_SEC_ITEM_NOT_FOUND = -25300
# Core Foundation counts time from 2001-01-01 UTC, the Unix epoch from 1970.
CF_ABSOLUTE_TIME_EPOCH = 978307200
# What a person sets on an entry besides its value, by request field and
# Keychain attribute. kSecAttrDescription is the item's kind.
DETAILS = (("kind", "kSecAttrDescription"), ("notes", "kSecAttrComment"))
CREATED = "kSecAttrCreationDate"
MODIFIED = "kSecAttrModificationDate"
# kSecAttrGeneric holds what the owner decided about programs' use of the
# item, as a JSON object: program_access lets mk get return its value, and
# ask_before_use makes every read for a program wait for the owner. Only a
# member that is true counts. Other members are kept; missing or malformed
# data sets neither.
MARKS = "kSecAttrGeneric"
MARK_OPERATIONS = {
    "grant": ("program_access", True),
    "revoke": ("program_access", False),
    "ask_on": ("ask_before_use", True),
    "ask_off": ("ask_before_use", False),
}


class HostError(Exception):
    pass


class NotGranted(Exception):
    pass


class Changed(Exception):
    pass


def unconfirmed(account, item, confirmed):
    if not item["ask_before_use"] or (account in confirmed and confirmed[account] is None):
        return None
    if not item.get("id") or "modified" not in item:
        raise Changed()
    revision = item["id"] + ":" + str(item["modified"])
    return revision if confirmed.get(account) != revision else None


class Keychain:
    def __init__(self):
        self.sec = ctypes.CDLL(SECURITY)
        self.cf = ctypes.CDLL(CORE_FOUNDATION)
        self.owned = []
        p = ctypes.c_void_p
        long = ctypes.c_long
        for library, name, result, arguments in [
            (self.cf, "CFStringCreateWithBytes", p, [p, ctypes.c_char_p, long, ctypes.c_uint32, ctypes.c_bool]),
            (self.cf, "CFStringGetLength", long, [p]),
            (self.cf, "CFStringGetMaximumSizeForEncoding", long, [long, ctypes.c_uint32]),
            (self.cf, "CFStringGetCString", ctypes.c_bool, [p, ctypes.c_char_p, long, ctypes.c_uint32]),
            (self.cf, "CFDictionaryCreateMutable", p, [p, long, p, p]),
            (self.cf, "CFDictionarySetValue", None, [p, p, p]),
            (self.cf, "CFDictionaryGetValue", p, [p, p]),
            (self.cf, "CFArrayGetCount", long, [p]),
            (self.cf, "CFArrayGetValueAtIndex", p, [p, long]),
            (self.cf, "CFDataCreate", p, [p, ctypes.c_char_p, long]),
            (self.cf, "CFDataGetLength", long, [p]),
            (self.cf, "CFDataGetBytePtr", p, [p]),
            (self.cf, "CFDataGetTypeID", ctypes.c_ulong, []),
            (self.cf, "CFGetTypeID", ctypes.c_ulong, [p]),
            (self.cf, "CFDateGetAbsoluteTime", ctypes.c_double, [p]),
            (self.cf, "CFRelease", None, [p]),
            (self.sec, "SecTaskCreateFromSelf", p, [p]),
            (self.sec, "SecTaskCopyValueForEntitlement", p, [p, p, p]),
            (self.sec, "SecItemAdd", ctypes.c_int32, [p, p]),
            (self.sec, "SecItemUpdate", ctypes.c_int32, [p, p]),
            (self.sec, "SecItemCopyMatching", ctypes.c_int32, [p, ctypes.POINTER(p)]),
            (self.sec, "SecItemDelete", ctypes.c_int32, [p]),
        ]:
            function = getattr(library, name)
            function.restype = result
            function.argtypes = arguments

    def own(self, pointer):
        if not pointer:
            raise MemoryError("Core Foundation returned no object")
        self.owned.append(pointer)
        return pointer

    def close(self):
        for pointer in reversed(self.owned):
            self.cf.CFRelease(pointer)
        self.owned = []

    def string(self, text):
        data = text.encode("utf-8")
        return self.own(self.cf.CFStringCreateWithBytes(None, data, len(data), UTF8, False))

    def text(self, cf_string):
        size = self.cf.CFStringGetMaximumSizeForEncoding(self.cf.CFStringGetLength(cf_string), UTF8) + 1
        buffer = ctypes.create_string_buffer(size)
        if not self.cf.CFStringGetCString(cf_string, buffer, size, UTF8):
            return None
        return buffer.value.decode("utf-8")

    def data(self, cf_data):
        return ctypes.string_at(self.cf.CFDataGetBytePtr(cf_data), self.cf.CFDataGetLength(cf_data))

    def constant(self, name, library=None):
        return ctypes.c_void_p.in_dll(library or self.sec, name)

    def dictionary(self, pairs):
        dictionary = self.own(self.cf.CFDictionaryCreateMutable(None, 0, None, None))
        for key, value in pairs:
            self.cf.CFDictionarySetValue(dictionary, self.constant(key), value)
        return dictionary

    def check_host(self):
        # The helper only works under Apple's interpreter; this turns the
        # Keychain's later entitlement error into an actionable message.
        task = self.own(self.sec.SecTaskCreateFromSelf(None))
        identifier = self.sec.SecTaskCopyValueForEntitlement(
            task, self.string("com.apple.application-identifier"), None
        )
        if not identifier:
            raise HostError("the interpreter has no application identifier")
        self.own(identifier)
        if self.text(identifier) != APPLE_PYTHON:
            raise HostError("the interpreter is not Apple's com.apple.python3")

    def query(self, service, account=None, extra=()):
        true = self.constant("kCFBooleanTrue", self.cf)
        pairs = [
            ("kSecClass", self.constant("kSecClassGenericPassword")),
            ("kSecAttrService", self.string(service)),
            # Every query selects synchronizable items, which live only in
            # the data protection Keychain that iCloud Keychain syncs.
            ("kSecAttrSynchronizable", true),
        ]
        if account is not None:
            pairs.append(("kSecAttrAccount", self.string(account)))
        return self.dictionary(pairs + list(extra))

    def items(self, service):
        true = self.constant("kCFBooleanTrue", self.cf)
        query = self.query(service, extra=[
            ("kSecReturnAttributes", true),
            ("kSecMatchLimit", self.constant("kSecMatchLimitAll")),
        ])
        result = ctypes.c_void_p()
        status = self.sec.SecItemCopyMatching(query, ctypes.byref(result))
        if status == ERR_SEC_ITEM_NOT_FOUND:
            return 0, []
        if status != 0:
            return status, None
        self.own(result.value)
        items = []
        for index in range(self.cf.CFArrayGetCount(result)):
            item = self.item(self.cf.CFArrayGetValueAtIndex(result, index))
            if item is not None:
                items.append(item)
        return 0, items

    def item(self, attributes):
        get = self.cf.CFDictionaryGetValue
        account = get(attributes, self.constant("kSecAttrAccount"))
        name = self.text(account) if account else None
        if name is None:
            return None
        item = {"account": name}
        created = get(attributes, self.constant(CREATED))
        if created:
            item["id"] = self.cf.CFDateGetAbsoluteTime(created).hex()
        modified = get(attributes, self.constant(MODIFIED))
        if modified:
            item["modified"] = self.cf.CFDateGetAbsoluteTime(modified) + CF_ABSOLUTE_TIME_EPOCH
        for field, attribute in DETAILS:
            text = get(attributes, self.constant(attribute))
            if text:
                item[field] = self.text(text) or ""
        marks = self.marks(attributes)
        for mark in ("program_access", "ask_before_use"):
            item[mark] = marks.get(mark) is True
        return item

    def marks(self, attributes):
        data = self.cf.CFDictionaryGetValue(attributes, self.constant(MARKS))
        if data and self.cf.CFGetTypeID(data) == self.cf.CFDataGetTypeID():
            try:
                marks = json.loads(self.data(data))
                if isinstance(marks, dict):
                    return marks
            except ValueError:
                pass
        return {}

    def get(self, service, account, confirmed):
        true = self.constant("kCFBooleanTrue", self.cf)
        # The grant and the value come from one lookup, so they belong to
        # the same item, and the value never leaves without the grant.
        query = self.query(service, account, [
            ("kSecReturnData", true),
            ("kSecReturnAttributes", true),
            ("kSecMatchLimit", self.constant("kSecMatchLimitOne")),
        ])
        result = ctypes.c_void_p()
        status = self.sec.SecItemCopyMatching(query, ctypes.byref(result))
        if status != 0:
            return status, None
        self.own(result.value)
        item = self.item(result)
        if not item["program_access"]:
            raise NotGranted()
        revision = unconfirmed(account, item, confirmed)
        if revision:
            return 0, {"unconfirmed": {account: revision}}
        value = self.cf.CFDictionaryGetValue(result, self.constant("kSecValueData"))
        return 0, {"value": base64.b64encode(self.data(value)).decode("ascii")}

    def read(self, service, accounts, confirmed):
        true = self.constant("kCFBooleanTrue", self.cf)
        values = {}
        # An item that asks before use comes from the same lookup as its
        # value, which stays here until the owner confirmed the read.
        asking = {}
        for account in accounts:
            # The kind comes from the lookup that returns the value, so a
            # value saved with another kind since the listing is never
            # handed to a command by the old one.
            query = self.query(service, account, [
                ("kSecReturnData", true),
                ("kSecReturnAttributes", true),
                ("kSecMatchLimit", self.constant("kSecMatchLimitOne")),
            ])
            result = ctypes.c_void_p()
            status = self.sec.SecItemCopyMatching(query, ctypes.byref(result))
            if status == ERR_SEC_ITEM_NOT_FOUND:
                continue
            if status != 0:
                return status, None
            self.own(result.value)
            item = self.item(result)
            revision = unconfirmed(account, item, confirmed)
            if revision:
                asking[account] = revision
                continue
            value = self.cf.CFDictionaryGetValue(result, self.constant("kSecValueData"))
            stored = {"value": base64.b64encode(self.data(value)).decode("ascii")}
            if item.get("kind"):
                stored["kind"] = item["kind"]
            values[account] = stored
        if asking:
            return 0, {"unconfirmed": asking}
        return 0, {"values": values}

    def value_data(self, value):
        return self.own(self.cf.CFDataCreate(None, value, len(value)))

    def add(self, service, account, value, details):
        attributes = [
            ("kSecValueData", self.value_data(value)),
            ("kSecAttrLabel", self.string("Maskey: " + account)),
            # Synchronizable items cannot use a ThisDeviceOnly class.
            # AfterFirstUnlock keeps entries usable by unattended jobs while
            # the screen is locked, once the Mac has been unlocked after boot.
            ("kSecAttrAccessible", self.constant("kSecAttrAccessibleAfterFirstUnlock")),
        ]
        for field, attribute in DETAILS:
            if details.get(field):
                attributes.append((attribute, self.string(details[field])))
        return self.sec.SecItemAdd(self.query(service, account, attributes), None)

    def update(self, service, account, value):
        changes = self.dictionary([("kSecValueData", self.value_data(value))])
        return self.sec.SecItemUpdate(self.query(service, account), changes)

    def edit(self, service, account, to, value, details):
        changes = []
        if to != account:
            changes += [
                ("kSecAttrAccount", self.string(to)),
                ("kSecAttrLabel", self.string("Maskey: " + to)),
            ]
        if value is not None:
            changes.append(("kSecValueData", self.value_data(value)))
        if details is not None:
            changes += [(attribute, self.string(details.get(field, ""))) for field, attribute in DETAILS]
        return self.sec.SecItemUpdate(self.query(service, account), self.dictionary(changes))

    def set_mark(self, service, account, identity, mark, on):
        # The item's other marks are read first, since the attribute is
        # written whole.
        query = self.query(service, account, [
            ("kSecReturnAttributes", self.constant("kCFBooleanTrue", self.cf)),
            ("kSecMatchLimit", self.constant("kSecMatchLimitOne")),
        ])
        result = ctypes.c_void_p()
        status = self.sec.SecItemCopyMatching(query, ctypes.byref(result))
        if status != 0:
            return status
        self.own(result.value)
        created = self.cf.CFDictionaryGetValue(result, self.constant(CREATED))
        modified = self.cf.CFDictionaryGetValue(result, self.constant(MODIFIED))
        if not created or not modified or self.cf.CFDateGetAbsoluteTime(created).hex() != identity:
            raise Changed()
        marks = json.dumps(dict(self.marks(result), **{mark: on})).encode("ascii")
        changes = self.dictionary([(MARKS, self.value_data(marks))])
        # A rename or sync can replace the item or its marks even under the local lock.
        query = self.query(service, account, [(CREATED, created), (MODIFIED, modified)])
        status = self.sec.SecItemUpdate(query, changes)
        if status == ERR_SEC_ITEM_NOT_FOUND:
            raise Changed()
        return status

    def delete(self, service, account):
        return self.sec.SecItemDelete(self.query(service, account))

    def local_query(self, service, account, extra=()):
        # An item that stays on this Mac. Without the data protection flag,
        # a query for an item that does not sync selects the file-based
        # Keychain, which has other access rules.
        return self.dictionary([
            ("kSecClass", self.constant("kSecClassGenericPassword")),
            ("kSecAttrService", self.string(service)),
            ("kSecAttrAccount", self.string(account)),
            ("kSecUseDataProtectionKeychain", self.constant("kCFBooleanTrue", self.cf)),
            ("kSecAttrSynchronizable", self.constant("kCFBooleanFalse", self.cf)),
        ] + list(extra))

    def local_get(self, service, account):
        query = self.local_query(service, account, [
            ("kSecReturnData", self.constant("kCFBooleanTrue", self.cf)),
            ("kSecMatchLimit", self.constant("kSecMatchLimitOne")),
        ])
        result = ctypes.c_void_p()
        status = self.sec.SecItemCopyMatching(query, ctypes.byref(result))
        if status != 0:
            return status, None
        self.own(result.value)
        return 0, {"value": base64.b64encode(self.data(result)).decode("ascii")}

    def local_set(self, service, account, value):
        data = self.value_data(value)
        status = self.sec.SecItemUpdate(self.local_query(service, account), self.dictionary([("kSecValueData", data)]))
        if status != ERR_SEC_ITEM_NOT_FOUND:
            return status
        return self.sec.SecItemAdd(self.local_query(service, account, [
            ("kSecValueData", data),
            ("kSecAttrLabel", self.string("Maskey: " + account)),
            ("kSecAttrAccessible", self.constant("kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly")),
        ]), None)

    def local_delete(self, service, account):
        return self.sec.SecItemDelete(self.local_query(service, account))


def handle(keychain, request):
    operation = request["op"]
    service = request["service"]
    if operation == "check":
        return 0, {}
    if operation == "items":
        status, items = keychain.items(service)
        return status, {"items": items}
    # Only the window's own reads send null for a requested account.
    confirmed = request.get("confirmed")
    if not isinstance(confirmed, dict):
        confirmed = {}
    if operation == "read":
        return keychain.read(service, request["accounts"], confirmed)
    account = request["account"]
    if operation == "get":
        return keychain.get(service, account, confirmed)
    if operation == "add":
        value = base64.b64decode(request["value"], validate=True)
        return keychain.add(service, account, value, request.get("details", {})), {}
    if operation == "update":
        return keychain.update(service, account, base64.b64decode(request["value"], validate=True)), {}
    if operation == "edit":
        value = request.get("value")
        if value is not None:
            value = base64.b64decode(value, validate=True)
        return keychain.edit(service, account, request["to"], value, request.get("details")), {}
    if operation in MARK_OPERATIONS:
        # The window and service write different members of one attribute.
        # Lock the service directory across the read and write on this Mac.
        directory = os.path.join(os.path.expanduser("~/Library/Application Support"), service)
        os.makedirs(directory, mode=0o700, exist_ok=True)
        fd = os.open(directory, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        try:
            fcntl.flock(fd, fcntl.LOCK_EX)
            return keychain.set_mark(service, account, request.get("id"), *MARK_OPERATIONS[operation]), {}
        finally:
            os.close(fd)
    if operation == "delete":
        return keychain.delete(service, account), {}
    if operation == "local_get":
        return keychain.local_get(service, account)
    if operation == "local_set":
        return keychain.local_set(service, account, base64.b64decode(request["value"], validate=True)), {}
    if operation == "local_delete":
        return keychain.local_delete(service, account), {}
    raise ValueError("unknown operation")


def respond(document):
    sys.stdout.write(json.dumps(document) + "\n")
    sys.stdout.flush()


def main():
    try:
        keychain = Keychain()
        keychain.check_host()
    except HostError as error:
        respond({"error": {"stage": "host", "message": str(error)}})
        return 1
    except Exception as error:
        respond({"error": {"stage": "host", "message": type(error).__name__}})
        return 1
    respond({"ready": True})
    try:
        status, result = handle(keychain, json.loads(sys.stdin.buffer.read()))
    except Changed:
        respond({"error": {"stage": "conflict"}})
        return 1
    except NotGranted:
        respond({"error": {"stage": "not_granted"}})
        return 1
    except Exception as error:
        # The type name only: messages and tracebacks can quote the request.
        respond({"error": {"stage": "request", "message": type(error).__name__}})
        return 1
    finally:
        keychain.close()
    if status != 0:
        respond({"error": {"stage": "keychain", "os_status": status}})
        return 1
    respond(result)
    return 0


if __name__ == "__main__":
    sys.exit(main())
