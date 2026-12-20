"""Check Noble GA completeness and request an import only while idle."""
import json
import subprocess
import sys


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
    for image in resources:
        if image["name"] != "ubuntu/noble" or image["architecture"] != "amd64/ga-24.04":
            continue
        found = True
        image_id = image["id"]
        if type(image_id) is not int or image_id <= 0:
            raise ValueError("invalid resource ID")
        detail = json.loads(maas("boot-resource", "read", str(image_id)))
        if any(detail[key] != image[key] for key in ("id", "name", "architecture")):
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
