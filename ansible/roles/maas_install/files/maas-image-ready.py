"""Check Noble GA completeness and request an import only while idle."""
import json
import subprocess
import sys


def image_identity(image):
    if not isinstance(image, dict):
        raise ValueError("invalid resource")
    image_id = image.get("id")
    if type(image_id) is not int or image_id <= 0:
        raise ValueError("invalid resource ID")
    name, arch = image.get("name"), image.get("architecture")
    if any(not isinstance(s, str) or not s or s.strip() != s for s in (name, arch)):
        raise ValueError("incomplete image identity")
    return image_id, name, arch


def reconcile(profile):
    def maas(*args):
        result = subprocess.run(
            ["maas", profile, *args], capture_output=True, check=True, timeout=60
        )
        return result.stdout

    resources = json.loads(maas("boot-resources", "read"))
    if not isinstance(resources, list):
        raise ValueError("invalid resource list")
    found = False
    complete = True
    identities = [image_identity(image) for image in resources]
    if len({image_id for image_id, _, _ in identities}) != len(identities):
        raise ValueError("duplicate resource ID")
    for image_id, name, arch in identities:
        if name != "ubuntu/noble" or arch != "amd64/ga-24.04":
            continue
        found = True
        detail = json.loads(maas("boot-resource", "read", str(image_id)))
        if image_identity(detail) != (image_id, name, arch):
            raise ValueError("resource identity changed")
        sets = detail["sets"]
        if not isinstance(sets, dict):
            raise ValueError("invalid image sets")
        if not sets:
            complete = False
        for entry in sets.values():
            if not isinstance(entry["complete"], bool):
                raise ValueError("invalid image status")
            if not entry["complete"]:
                complete = False

    importing = json.loads(maas("boot-resources", "is-importing"))
    if not isinstance(importing, bool):
        raise ValueError("unknown import status")
    if importing:
        return "pending"
    if found and complete:
        return "ready"
    maas("boot-resources", "import")
    return "requested"


if __name__ == "__main__":
    try:
        print(reconcile(sys.argv[1]))
    except (KeyError, TypeError, ValueError, OSError, subprocess.SubprocessError):
        sys.exit("Cannot verify MAAS image readiness or request import. Check the controller before retrying.")
