// Compiled into the development test target only. WDA itself stays on loopback.
// The paired host sends one request at a time through the runner sandbox.
#import <Foundation/Foundation.h>
#import <arpa/inet.h>
#import <fcntl.h>
#import <unistd.h>

// The paired host and this runner keep two sandbox files open per launch.
// Both directions use big-endian (sequence, byte count) headers. The runner
// truncates consumed requests and the host truncates consumed replies.
static NSFileHandle *AicoOpenFile(NSString *path)
{
  int fd = open(path.fileSystemRepresentation, O_CREAT | O_EXCL | O_RDWR, 0600);
  return fd < 0 ? nil : [[NSFileHandle alloc] initWithFileDescriptor:fd closeOnDealloc:YES];
}

static NSData *AicoReadCommand(int input, int output, uint32_t sequence)
{
  uint32_t header[2];
  if (pread(input, header, sizeof(header), 0) != sizeof(header) || ntohl(header[0]) != sequence) {
    return nil;
  }
  uint32_t length = ntohl(header[1]);
  if (!length || length > 1024 * 1024) {
    return nil;
  }
  NSMutableData *command = [NSMutableData dataWithLength:length];
  if (pread(input, command.mutableBytes, length, sizeof(header)) != length ||
      ftruncate(output, 0) || ftruncate(input, 0)) {
    return nil;
  }
  return command;
}

static void AicoWriteReply(int output, uint32_t sequence, NSData *reply)
{
  if (reply.length > 32 * 1024 * 1024) {
    reply = [@"{}" dataUsingEncoding:NSUTF8StringEncoding];
  }
  uint32_t header[] = {htonl(sequence), htonl((uint32_t)reply.length)};
  NSMutableData *frame = [NSMutableData dataWithBytes:header length:sizeof(header)];
  [frame appendData:reply];
  // A short write fails closed. The host never accepts an incomplete frame.
  pwrite(output, frame.bytes, frame.length, 0);
}

static BOOL AicoStartWDAChannel(void)
{
  NSString *channel = NSProcessInfo.processInfo.environment[@"AICO_WDA_CHANNEL"];
  if (![NSProcessInfo.processInfo.environment[@"USE_IP"] isEqualToString:@"127.0.0.1"] ||
      !channel || ![[NSUUID alloc] initWithUUIDString:channel]) {
    return NO;
  }
  NSString *directory = [NSTemporaryDirectory() stringByAppendingPathComponent:channel];
  NSFileManager *files = NSFileManager.defaultManager;
  BOOL framed = [NSProcessInfo.processInfo.environment[@"AICO_WDA_FRAMES"] isEqual:@"1"];
  NSString *staging = framed ? [directory stringByAppendingString:@".opening"] : directory;
  if (![files createDirectoryAtPath:staging withIntermediateDirectories:NO attributes:nil error:nil]) {
    return NO;
  }
  NSString *inbox = [directory stringByAppendingPathComponent:@"request"];
  NSString *outbox = [directory stringByAppendingPathComponent:@"response"];
  NSFileHandle *input = nil;
  NSFileHandle *output = nil;
  if (framed) {
    output = AicoOpenFile([staging stringByAppendingPathComponent:@"out.v1"]);
    input = AicoOpenFile([staging stringByAppendingPathComponent:@"in.v1"]);
    if (!input || !output || ![files moveItemAtPath:staging toPath:directory error:nil]) {
      return NO;
    }
  }
  __block uint32_t sequence = 1;
  NSURLSessionConfiguration *config = NSURLSessionConfiguration.ephemeralSessionConfiguration;
  config.URLCache = nil;
  config.timeoutIntervalForResource = 25;
  NSURLSession *session = [NSURLSession sessionWithConfiguration:config];
  dispatch_queue_t queue = dispatch_queue_create("io.aiden.wda.channel", DISPATCH_QUEUE_SERIAL);
  // ARC otherwise releases the source when this function returns.
  static dispatch_source_t timer;
  timer = dispatch_source_create(DISPATCH_SOURCE_TYPE_TIMER, 0, 0, queue);
  dispatch_source_set_timer(timer, DISPATCH_TIME_NOW, (input ? 20 : 50) * NSEC_PER_MSEC, 5 * NSEC_PER_MSEC);
  __block BOOL busy = NO;
  __block NSDate *lastRequest = NSDate.date;
  __block NSDate *replyExpiry = nil;
  dispatch_source_set_event_handler(timer, ^{
    if (busy) {
      return;
    }
    NSData *data;
    if (input) {
      // If the host vanished mid-transfer, expire any unread response.
      if (replyExpiry && replyExpiry.timeIntervalSinceNow <= 0) {
        ftruncate(output.fileDescriptor, 0);
        replyExpiry = nil;
      }
      data = AicoReadCommand(input.fileDescriptor, output.fileDescriptor, sequence);
      if (!data) {
        return;
      }
    } else {
      // Expire any unread screenshot if the host disconnected mid-request.
      if ([files fileExistsAtPath:outbox] && -lastRequest.timeIntervalSinceNow > 60) {
        [files removeItemAtPath:outbox error:nil];
      }
      if (![files fileExistsAtPath:inbox]) {
        return;
      }
      data = [NSData dataWithContentsOfFile:inbox];
      if (!data || ![files removeItemAtPath:inbox error:nil]) {
        return;
      }
      lastRequest = NSDate.date;
    }
    NSDictionary *command = [NSJSONSerialization JSONObjectWithData:data options:(NSJSONReadingOptions)0 error:nil];
    if (![command isKindOfClass:NSDictionary.class]) {
      return;
    }
    NSString *path = command[@"path"];
    NSString *method = command[@"method"];
    if (![path isKindOfClass:NSString.class] || ![path hasPrefix:@"/"] ||
        !([method isEqual:@"GET"] || [method isEqual:@"POST"])) {
      return;
    }
    NSURL *url = [NSURL URLWithString:[@"http://127.0.0.1:8100" stringByAppendingString:path]];
    if (!url) {
      return;
    }
    NSMutableURLRequest *request = [NSMutableURLRequest requestWithURL:url];
    request.HTTPMethod = method;
    NSDictionary *payload = command[@"body"];
    if ([payload isKindOfClass:NSDictionary.class]) {
      [request setValue:@"application/json" forHTTPHeaderField:@"Content-Type"];
      request.HTTPBody = [NSJSONSerialization dataWithJSONObject:payload options:(NSJSONWritingOptions)0 error:nil];
    }
    busy = YES;
    [[session dataTaskWithRequest:request completionHandler:^(NSData *body, NSURLResponse *response, NSError *error) {
      dispatch_async(queue, ^{
        NSData *reply = error || body.length == 0 ? [@"{}" dataUsingEncoding:NSUTF8StringEncoding] : body;
        if (output) {
          AicoWriteReply(output.fileDescriptor, sequence++, reply);
          replyExpiry = [NSDate dateWithTimeIntervalSinceNow:60];
        } else {
          [reply writeToFile:outbox atomically:YES];
        }
        busy = NO;
      });
    }] resume];
  });
  dispatch_resume(timer);
  return YES;
}
