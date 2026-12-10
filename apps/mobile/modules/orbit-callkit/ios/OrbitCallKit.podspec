Pod::Spec.new do |s|
  s.name           = 'OrbitCallKit'
  s.version        = '1.0.0'
  s.summary        = 'Calls ring through CallKit with VoIP pushes (PushKit).'
  s.description    = 'Orbit calls on the iPhone: PushKit, CallKit and the WebRTC audio session.'
  s.author         = 'Orbit'
  s.homepage       = 'https://orbit.so'
  s.license        = 'UNLICENSED'
  s.platforms      = { :ios => '15.1' }
  s.source         = { git: '' }
  s.static_framework = true
  s.dependency 'ExpoModulesCore'
  s.frameworks     = 'CallKit', 'PushKit', 'AVFoundation'
  s.source_files   = '**/*.{h,m,swift}'
  # The call sounds (also Android's res/raw, see android/build.gradle); CallKit's ringtone must be in the app bundle.
  s.resources      = 'sounds/raw/*.wav'
end
