import AVFoundation
import Darwin
import Foundation

/// Captures 16kHz mono Int16 PCM chunks from the default microphone when voice streaming is enabled.
final class MicAudioCapturer {
    private var engine: AVAudioEngine?
    private var converter: AVAudioConverter?
    private var isRunning = false
    private let onPCMChunk: (Int, Data) -> Void
    private let onError: (String) -> Void

    init(onPCMChunk: @escaping (Int, Data) -> Void, onError: @escaping (String) -> Void) {
        self.onPCMChunk = onPCMChunk
        self.onError = onError
    }

    func setEnabled(_ enabled: Bool) {
        if enabled && !isRunning {
            start()
        } else if !enabled && isRunning {
            stop()
        }
    }

    private func start() {
        let eng = AVAudioEngine()
        let input = eng.inputNode
        let hwFormat = input.outputFormat(forBus: 0)
        guard hwFormat.sampleRate > 0 && hwFormat.channelCount > 0 else {
            onError("no valid audio input device available")
            return
        }
        guard let targetFormat = AVAudioFormat(commonFormat: .pcmFormatInt16, sampleRate: 16000, channels: 1, interleaved: true),
              let conv = AVAudioConverter(from: hwFormat, to: targetFormat) else {
            onError("failed to initialize 16kHz PCM16 audio converter")
            return
        }
        self.converter = conv

        input.installTap(onBus: 0, bufferSize: 2048, format: hwFormat) { [weak self] buffer, _ in
            guard let self = self, let conv = self.converter else { return }
            let ratio = targetFormat.sampleRate / hwFormat.sampleRate
            let outCapacity = AVAudioFrameCount(Double(buffer.frameLength) * ratio) + 32
            guard let outBuf = AVAudioPCMBuffer(pcmFormat: targetFormat, frameCapacity: outCapacity) else { return }

            var consumed = false
            var convErr: NSError?
            conv.convert(to: outBuf, error: &convErr) { _, outStatus in
                if consumed {
                    outStatus.pointee = .noDataNow
                    return nil
                }
                consumed = true
                outStatus.pointee = .haveData
                return buffer
            }
            if convErr == nil, outBuf.frameLength > 0, let ptr = outBuf.int16ChannelData?[0] {
                let byteCount = Int(outBuf.frameLength) * MemoryLayout<Int16>.size
                let data = Data(bytes: ptr, count: byteCount)
                self.onPCMChunk(16000, data)
            }
        }

        do {
            try eng.start()
            self.engine = eng
            self.isRunning = true
        } catch {
            input.removeTap(onBus: 0)
            onError("AVAudioEngine start failed: \(error.localizedDescription)")
        }
    }

    func stop() {
        guard isRunning else { return }
        engine?.inputNode.removeTap(onBus: 0)
        engine?.stop()
        engine = nil
        converter = nil
        isRunning = false
    }
}

/// Line-delimited JSON (NDJSON) Unix Domain Socket server connecting Swift Driver <-> Go Agent Core.
final class UDSServer {
    private let socketPath: String
    private var listenFD: Int32 = -1
    private var acceptSource: DispatchSourceRead?
    private let ioQueue = DispatchQueue(label: "com.guix4ever.niangao.driver.uds", qos: .userInteractive)
    private let writeLock = NSLock()
    private var clientFDs: Set<Int32> = []

    private let onClientConnected: (Int32) -> Void
    private let onCommand: (DriverCommand) -> Void

    init(socketPath: String, onClientConnected: @escaping (Int32) -> Void, onCommand: @escaping (DriverCommand) -> Void) {
        self.socketPath = socketPath
        self.onClientConnected = onClientConnected
        self.onCommand = onCommand
    }

    func start() throws {
        unlink(socketPath)
        let fd = socket(AF_UNIX, SOCK_STREAM, 0)
        guard fd >= 0 else {
            throw NSError(domain: NSPOSIXErrorDomain, code: Int(errno), userInfo: [NSLocalizedDescriptionKey: "socket(AF_UNIX) failed"])
        }

        // Prevent SIGPIPE crash when a client disconnects mid-write
        var noSigPipe: Int32 = 1
        setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &noSigPipe, socklen_t(MemoryLayout<Int32>.size))

        var addr = sockaddr_un()
        addr.sun_family = sa_family_t(AF_UNIX)
        let pathBytes = socketPath.utf8CString
        let maxLen = MemoryLayout.size(ofValue: addr.sun_path)
        guard pathBytes.count <= maxLen else {
            close(fd)
            throw NSError(domain: "NiangaoDriver", code: 400, userInfo: [NSLocalizedDescriptionKey: "socket path too long: \(socketPath)"])
        }
        withUnsafeMutableBytes(of: &addr.sun_path) { rawBuf in
            for (idx, b) in pathBytes.enumerated() {
                rawBuf[idx] = UInt8(bitPattern: b)
            }
        }

        let bindRes = withUnsafePointer(to: &addr) { ptr in
            ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { saPtr in
                bind(fd, saPtr, socklen_t(MemoryLayout<sockaddr_un>.size))
            }
        }
        guard bindRes == 0 else {
            let err = errno
            close(fd)
            throw NSError(domain: NSPOSIXErrorDomain, code: Int(err), userInfo: [NSLocalizedDescriptionKey: "bind(\(socketPath)) failed"])
        }
        chmod(socketPath, 0o600)

        guard listen(fd, 8) == 0 else {
            let err = errno
            close(fd)
            throw NSError(domain: NSPOSIXErrorDomain, code: Int(err), userInfo: [NSLocalizedDescriptionKey: "listen() failed"])
        }

        let flags = fcntl(fd, F_GETFL, 0)
        _ = fcntl(fd, F_SETFL, flags | O_NONBLOCK)
        self.listenFD = fd

        let src = DispatchSource.makeReadSource(fileDescriptor: fd, queue: ioQueue)
        src.setEventHandler { [weak self] in
            self?.acceptPendingClients()
        }
        src.setCancelHandler {
            close(fd)
        }
        self.acceptSource = src
        src.resume()
    }

    func stop() {
        acceptSource?.cancel()
        acceptSource = nil
        writeLock.lock()
        let fds = clientFDs
        clientFDs.removeAll()
        writeLock.unlock()
        for cfd in fds {
            close(cfd)
        }
        unlink(socketPath)
    }

    func broadcast(_ event: DriverEvent) {
        let encoder = JSONEncoder()
        guard var data = try? encoder.encode(event) else { return }
        data.append(0x0A) // '\n'

        writeLock.lock()
        let targets = Array(clientFDs)
        writeLock.unlock()

        for fd in targets {
            sendRaw(data, to: fd)
        }
    }

    func send(_ event: DriverEvent, to fd: Int32) {
        let encoder = JSONEncoder()
        guard var data = try? encoder.encode(event) else { return }
        data.append(0x0A)
        sendRaw(data, to: fd)
    }

    private func sendRaw(_ data: Data, to fd: Int32) {
        writeLock.lock()
        defer { writeLock.unlock() }
        guard clientFDs.contains(fd) else { return }

        data.withUnsafeBytes { rawBuf in
            guard let base = rawBuf.baseAddress else { return }
            var sent = 0
            while sent < data.count {
                let n = Darwin.write(fd, base.advanced(by: sent), data.count - sent)
                if n > 0 {
                    sent += n
                } else if n < 0 && (errno == EINTR || errno == EAGAIN) {
                    usleep(500)
                    continue
                } else {
                    clientFDs.remove(fd)
                    close(fd)
                    break
                }
            }
        }
    }

    private func acceptPendingClients() {
        while true {
            var addr = sockaddr_un()
            var len = socklen_t(MemoryLayout<sockaddr_un>.size)
            let cfd = withUnsafeMutablePointer(to: &addr) { ptr in
                ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { saPtr in
                    accept(listenFD, saPtr, &len)
                }
            }
            if cfd < 0 {
                break
            }
            // On Darwin/BSD, accepted sockets inherit O_NONBLOCK from listenFD; clear it for dedicated reader/writer blocking I/O.
            let cFlags = fcntl(cfd, F_GETFL, 0)
            if cFlags >= 0 {
                _ = fcntl(cfd, F_SETFL, cFlags & ~O_NONBLOCK)
            }
            var noSigPipe: Int32 = 1
            setsockopt(cfd, SOL_SOCKET, SO_NOSIGPIPE, &noSigPipe, socklen_t(MemoryLayout<Int32>.size))

            writeLock.lock()
            clientFDs.insert(cfd)
            writeLock.unlock()

            onClientConnected(cfd)
            startClientReader(cfd)
        }
    }

    private func startClientReader(_ cfd: Int32) {
        DispatchQueue.global(qos: .userInteractive).async { [weak self] in
            var buffer = Data()
            var chunk = [UInt8](repeating: 0, count: 16384)
            let decoder = JSONDecoder()

            while true {
                let n = Darwin.read(cfd, &chunk, chunk.count)
                if n > 0 {
                    buffer.append(chunk, count: n)
                    while let nlIndex = buffer.firstIndex(of: 0x0A) {
                        let lineData = buffer.subdata(in: 0..<nlIndex)
                        buffer.removeSubrange(0...nlIndex)
                        if lineData.isEmpty { continue }
                        if let cmd = try? decoder.decode(DriverCommand.self, from: lineData) {
                            self?.onCommand(cmd)
                        }
                    }
                } else if n < 0 && errno == EINTR {
                    continue
                } else {
                    break
                }
            }

            guard let self = self else { return }
            self.writeLock.lock()
            let existed = self.clientFDs.remove(cfd) != nil
            self.writeLock.unlock()
            if existed {
                close(cfd)
            }
        }
    }
}
