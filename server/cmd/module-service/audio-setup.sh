#!/bin/sh
# DJOneHub 音频栈自启 (qdc507 + alsaucm + VoLTE 校准 + mavo-pcm-bridge)
# 2026-12-27 验证可用

VOICE_DIR=/usrdata/djonehub-voice
BRIDGE=/usrdata/mavo-pcm-bridge

# 1. 加载音频驱动 (qdc507 驱动从 MaVo GPL bundle 提取)
if ! lsmod 2>/dev/null | grep -q qdc507_aprv3; then
    insmod $VOICE_DIR/qdc507_aprv3.ko 2>/dev/null
    insmod $VOICE_DIR/qdc507_voice.ko 2>/dev/null
    sleep 3
fi
ls /dev/snd/pcmC0D4p >/dev/null 2>&1 || exit 1

# 2. alsaucm_test 守护 (自建 /run/alsaucm_test FIFO)
if ! ps | grep -v grep | grep -q alsaucm_test; then
    rm -f /run/alsaucm_test /run/mavo-alsaucm.log
    nohup /usr/bin/alsaucm_test </dev/null >> /run/mavo-alsaucm.log 2>&1 &
    sleep 2
fi
[ -p /run/alsaucm_test ] || exit 2

# 3. 注入 VoLTE 校准 (open → verb → enadev)
printf 'open snd_soc_msm_9x07_Tomtom_I2S\n' > /run/alsaucm_test
sleep 1
printf 'set _verb VoLTE\n' > /run/alsaucm_test
sleep 1
printf 'set _enadev Auxpcm Rx\n' > /run/alsaucm_test
sleep 1
printf 'set _enadev Auxpcm Tx\n' > /run/alsaucm_test
sleep 2

# 4. UAC gadget 音频使能 (iPhone USB 声卡通路)
[ -f /sys/class/android_usb/f_audio/audio_enable ] && echo 1 > /sys/class/android_usb/f_audio/audio_enable

# 5. mavo-pcm-bridge (GPL, hw:0,4 VoLTE 双向 PCM 路由会话)
if [ -x $BRIDGE ] && ! ps | grep -v grep | grep -q mavo-pcm-bridge; then
    nohup $BRIDGE --voice-route-session >> /run/mavo-bridge.log 2>&1 &
fi

exit 0
