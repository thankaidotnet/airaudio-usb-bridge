#!/system/bin/sh
# Magisk runs this when the module is removed: delete the bridge's logs and settings.
rm -rf /data/adb/pcm-bridge
